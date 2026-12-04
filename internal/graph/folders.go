package graph

import (
	"context"
	"encoding/json"
	"errors"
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
// with $expand on a mailFolder GET (Graph's "Get single-value property",
// mailFolder: Mail.Read). It counts the folder's own messages, not its
// child folders': the mailbox is the sum over every folder, hidden ones
// included (listing returns the top-level ones only; each child is
// traversed). Recoverable Items is not a mail folder there and has its own
// quota.

// FolderSizeProperty is PidTagMessageSizeExtended's id as Graph writes a
// proptag extended property.
const FolderSizeProperty = "Long 0x0E08"

// MaxFolders bounds the folders one measurement reads: info@ has a dozen or
// two; a tree past this is a fault, not a mailbox.
const MaxFolders = 2000

// folderPage is a page of folders as listing them answers.
type folderPage struct {
	Folders []struct {
		ID               string `json:"id"`
		ChildFolderCount int    `json:"childFolderCount"`
	} `json:"value"`
	Next string `json:"@odata.nextLink"`
}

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

// MailboxSize reads the size of every folder of mailbox, hidden ones and
// child folders included, and adds them up. A folder gone between listing
// and reading is skipped.
func (c *Client) MailboxSize(ctx context.Context, mailbox string) (MailboxSize, error) {
	var out MailboxSize
	q := url.Values{}
	q.Set("includeHiddenFolders", "true")
	q.Set("$top", "100")
	q.Set("$select", "id,childFolderCount")
	queue := []string{c.user(mailbox) + "/mailFolders?" + q.Encode()}
	var ids []string
	for len(queue) > 0 {
		link := queue[0]
		queue = queue[1:]
		for link != "" {
			if !strings.HasPrefix(link, c.base+"/") {
				return out, ErrForeignLink
			}
			raw, err := c.get(ctx, link, maxMeta, "")
			if errors.Is(err, ErrGone) {
				// A folder whose children were listed is gone.
				break
			}
			if err != nil {
				return out, err
			}
			var page folderPage
			if err := json.Unmarshal(raw, &page); err != nil {
				return out, errors.New("graph: a folder page that is not JSON")
			}
			for _, f := range page.Folders {
				if f.ID == "" {
					continue
				}
				ids = append(ids, f.ID)
				if len(ids) > MaxFolders {
					return out, ErrTooManyFolders
				}
				if f.ChildFolderCount > 0 {
					queue = append(queue, c.user(mailbox)+"/mailFolders/"+url.PathEscape(f.ID)+"/childFolders?"+q.Encode())
				}
			}
			link = page.Next
		}
	}
	for _, id := range ids {
		size, ok, err := c.folderSize(ctx, mailbox, id)
		if errors.Is(err, ErrGone) {
			continue
		}
		if err != nil {
			return out, err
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

// folderSize is folder id's PidTagMessageSizeExtended; ok is false when
// Graph answered the folder without it.
func (c *Client) folderSize(ctx context.Context, mailbox, id string) (int64, bool, error) {
	q := url.Values{}
	q.Set("$select", "id")
	q.Set("$expand", "singleValueExtendedProperties($filter=id eq '"+FolderSizeProperty+"')")
	raw, err := c.get(ctx, c.user(mailbox)+"/mailFolders/"+url.PathEscape(id)+"?"+q.Encode(), maxMeta, "")
	if err != nil {
		return 0, false, err
	}
	var folder struct {
		Properties []struct {
			ID    string `json:"id"`
			Value string `json:"value"`
		} `json:"singleValueExtendedProperties"`
	}
	if err := json.Unmarshal(raw, &folder); err != nil {
		return 0, false, errors.New("graph: a folder that is not JSON")
	}
	for _, p := range folder.Properties {
		if !isFolderSize(p.ID) {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(p.Value), 10, 64)
		if err != nil || n < 0 {
			return 0, false, nil
		}
		return n, true, nil
	}
	return 0, false, nil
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
