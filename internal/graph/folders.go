package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The mailbox's size (ticket 20, SPEC §10: info@ is 100 GB). Graph has no
// size on a mail folder (mailFolder's properties, v1.0 and beta $metadata,
// 2026-12-04: childFolderCount, displayName, isHidden, parentFolderId,
// totalItemCount, unreadItemCount; no sizeInBytes), and mailboxSettings
// none either; the Reports API's mailbox usage needs Reports.Read.All, an
// Entra application permission the skylab-skymail registration does not
// have (ADR-0100: Exchange RBAC for Applications scoped to info@ alone).
// What a folder holds is MAPI's PidTagMessageSizeExtended (0x0E08,
// PtypInteger64: "the aggregate size of messages in the folder",
// [MS-OXCFOLD] 2.2.2.2.1.10–11), read as a single-value extended property
// with $expand (Graph's "Get single-value property", mailFolder:
// Mail.Read): on the folder lists themselves, and on a folder's own GET
// (the documented form) for one a list answered without it. It counts the
// folder's own messages, not its child folders': the mailbox is the sum
// over its mail folders, hidden ones included (listing returns the
// top-level ones only; each child is traversed). Search folders
// (mailSearchFolder) are views of other folders' messages and are left
// out, or their messages would count twice. Recoverable Items, and the
// calendar and contacts, are not mail folders: they are not counted (they
// are small in info@; Exchange's TotalItemSize counts the last two).

// FolderSizeProperty is PidTagMessageSizeExtended's id as Graph writes a
// proptag extended property.
const FolderSizeProperty = "Long 0x0E08"

// MaxFolders bounds the folders one measurement reads: info@ has a dozen or
// two; a tree past this is a fault, not a mailbox.
const MaxFolders = 2000

// listedFolder is a folder as a list answers it, its size expanded.
type listedFolder struct {
	ID               string           `json:"id"`
	Type             string           `json:"@odata.type"`
	ChildFolderCount int              `json:"childFolderCount"`
	Properties       []singleProperty `json:"singleValueExtendedProperties"`
}

type singleProperty struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

// folderPage is a page of folders as listing them answers.
type folderPage struct {
	Folders []listedFolder `json:"value"`
	Next    string         `json:"@odata.nextLink"`
}

// searchFolderType is a search folder's @odata.type: a view, not a folder
// holding messages of its own.
const searchFolderType = "#microsoft.graph.mailSearchFolder"

// expandSize is the $expand asking for PidTagMessageSizeExtended.
const expandSize = "singleValueExtendedProperties($filter=id eq '" + FolderSizeProperty + "')"

// MailboxSize is a measurement of a mailbox.
type MailboxSize struct {
	// Bytes is the sum of every folder's PidTagMessageSizeExtended.
	Bytes int64
	// Folders is how many folders were read; Unsized how many of them did
	// not answer a size (Bytes is then a lower bound).
	Folders int
	Unsized int
}

// ErrTooManyFolders: the mailbox has more than MaxFolders folders.
var ErrTooManyFolders = errors.New("graph: more folders than SkyMail reads")

// MailboxSize reads the size of every mail folder of mailbox, hidden ones
// and child folders included (search folders left out), and adds them up.
// A folder gone between listing and reading is skipped.
func (c *Client) MailboxSize(ctx context.Context, mailbox string) (MailboxSize, error) {
	var out MailboxSize
	listed, err := c.listFolders(ctx, mailbox, true)
	var refused *Error
	if errors.As(err, &refused) && refused.Status == http.StatusBadRequest {
		// $expand on a folder collection is not in Graph's documentation:
		// refused, the lists go again without it, and each folder's own GET
		// (the documented form) reads its size.
		listed, err = c.listFolders(ctx, mailbox, false)
	}
	if err != nil {
		return out, err
	}
	for _, f := range listed {
		size, ok := sizeOf(f.Properties)
		if !ok {
			// The list did not expand it: the folder's own GET.
			var err error
			size, ok, err = c.folderSize(ctx, mailbox, f.ID)
			if errors.Is(err, ErrGone) {
				continue
			}
			if err != nil {
				return out, err
			}
		}
		out.Folders++
		if !ok {
			out.Unsized++
			continue
		}
		out.Bytes += size
	}
	return out, nil
}

// listFolders lists every mail folder of mailbox, hidden ones and child
// folders included, search folders left out; with expand, the lists carry
// each folder's size.
func (c *Client) listFolders(ctx context.Context, mailbox string, expand bool) ([]listedFolder, error) {
	q := url.Values{}
	q.Set("includeHiddenFolders", "true")
	q.Set("$top", "100")
	q.Set("$select", "id,childFolderCount")
	if expand {
		q.Set("$expand", expandSize)
	}
	queue := []string{c.user(mailbox) + "/mailFolders?" + q.Encode()}
	var listed []listedFolder
	for len(queue) > 0 {
		link := queue[0]
		queue = queue[1:]
		for link != "" {
			if !strings.HasPrefix(link, c.base+"/") {
				return nil, ErrForeignLink
			}
			raw, err := c.get(ctx, link, maxMeta, "")
			if errors.Is(err, ErrGone) {
				// A folder whose children were listed is gone.
				break
			}
			if err != nil {
				return nil, err
			}
			var page folderPage
			if err := json.Unmarshal(raw, &page); err != nil {
				return nil, errors.New("graph: a folder page that is not JSON")
			}
			for _, f := range page.Folders {
				if f.ID == "" || f.Type == searchFolderType {
					continue
				}
				listed = append(listed, f)
				if len(listed) > MaxFolders {
					return nil, ErrTooManyFolders
				}
				if f.ChildFolderCount > 0 {
					queue = append(queue, c.user(mailbox)+"/mailFolders/"+url.PathEscape(f.ID)+"/childFolders?"+q.Encode())
				}
			}
			link = page.Next
		}
	}
	return listed, nil
}

// folderSize is folder id's PidTagMessageSizeExtended; ok is false when
// Graph answered the folder without it.
func (c *Client) folderSize(ctx context.Context, mailbox, id string) (int64, bool, error) {
	q := url.Values{}
	q.Set("$select", "id")
	q.Set("$expand", expandSize)
	raw, err := c.get(ctx, c.user(mailbox)+"/mailFolders/"+url.PathEscape(id)+"?"+q.Encode(), maxMeta, "")
	if err != nil {
		return 0, false, err
	}
	var folder struct {
		Properties []singleProperty `json:"singleValueExtendedProperties"`
	}
	if err := json.Unmarshal(raw, &folder); err != nil {
		return 0, false, errors.New("graph: a folder that is not JSON")
	}
	size, ok := sizeOf(folder.Properties)
	return size, ok, nil
}

// sizeOf is PidTagMessageSizeExtended among properties; ok is false when it
// is not there or not a size.
func sizeOf(properties []singleProperty) (int64, bool) {
	for _, p := range properties {
		if !isFolderSize(p.ID) {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(p.Value), 10, 64)
		if err != nil || n < 0 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// isFolderSize says id names PidTagMessageSizeExtended: Graph may answer
// the tag in another case or without its leading zero ("Long 0xe08").
func isFolderSize(id string) bool {
	kind, tag, ok := strings.Cut(strings.TrimSpace(id), " ")
	if !ok || !strings.EqualFold(kind, "Long") {
		return false
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(tag), "0x"), 16, 32)
	return err == nil && n == 0x0E08
}
