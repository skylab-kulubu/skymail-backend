package fakegraph_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
)

// The mailbox's size (ticket 20): every folder's PidTagMessageSizeExtended,
// hidden and child folders included, added up.
func TestMailboxSize(t *testing.T) {
	ctx := context.Background()
	fake := fakegraph.New(info)
	client := fake.Graph()

	t.Run("an empty mailbox is its folders' nothing", func(t *testing.T) {
		got, err := client.MailboxSize(ctx, info)
		if err != nil || got.Bytes != 0 || got.Folders != 7 || got.Unsized != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})

	fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: dis}, To: []graph.EmailAddress{{Address: info}},
		Subject: "abc", HTML: "<p>1234</p>", Attachments: []graph.Attachment{{Name: "a.pdf", ContentType: "application/pdf", ContentBytes: make([]byte, 1000)}}})
	archive := fake.AddFolder(fakegraph.FolderID(graph.FolderInbox), "Eski", false, 5_000)
	fake.AddFolder(archive, "Daha eski", false, 7_000)
	fake.AddFolder("", "Gizli", true, 11_000)
	// A search folder is a view of others' messages: never counted.
	fake.AddSearchFolder("", "Okunmamışlar", 99_000)
	const expand = "singleValueExtendedProperties($filter=id eq 'Long 0x0E08')"

	t.Run("every mail folder, child and hidden ones too, search folders not", func(t *testing.T) {
		got, err := client.MailboxSize(ctx, info)
		message := int64(len("abc") + len("<p>1234</p>") + 1000)
		if err != nil || got.Bytes != message+5_000+7_000+11_000 || got.Folders != 10 || got.Unsized != 0 {
			t.Fatalf("%+v %v (message %d)", got, err, message)
		}
		var listed, children, sized int
		for _, r := range fake.Requests() {
			switch {
			case strings.HasSuffix(r.Path, "/mailFolders"):
				listed++
				if r.Query.Get("includeHiddenFolders") != "true" || r.Query.Get("$expand") != expand {
					t.Fatalf("listed without the hidden folders or the size: %v", r.Query)
				}
			case strings.HasSuffix(r.Path, "/childFolders"):
				children++
				if r.Query.Get("$expand") != expand {
					t.Fatalf("children without the size: %v", r.Query)
				}
			case strings.Contains(r.Path, "/mailFolders/"):
				sized++
			}
		}
		// Two runs, two of this one's folders with children (Inbox, Eski);
		// the lists carry the sizes: no folder read alone.
		if listed != 2 || children != 2 || sized != 0 {
			t.Fatalf("listed %d, children %d, sized %d", listed, children, sized)
		}
	})

	t.Run("a list without the sizes: each folder's own GET", func(t *testing.T) {
		fake.ListNoSizes(true)
		defer fake.ListNoSizes(false)
		before := len(fake.Requests())
		got, err := client.MailboxSize(ctx, info)
		message := int64(len("abc") + len("<p>1234</p>") + 1000)
		if err != nil || got.Bytes != message+5_000+7_000+11_000 || got.Folders != 10 || got.Unsized != 0 {
			t.Fatalf("%+v %v", got, err)
		}
		sized := 0
		for _, r := range fake.Requests()[before:] {
			if strings.Contains(r.Path, "/mailFolders/") && !strings.HasSuffix(r.Path, "/childFolders") {
				sized++
				if r.Query.Get("$expand") != expand {
					t.Fatalf("expand %q", r.Query.Get("$expand"))
				}
			}
		}
		if sized != 10 {
			t.Fatalf("%d folders read alone", sized)
		}
	})

	t.Run("a list refusing $expand (400): listed again without it, each folder's own GET", func(t *testing.T) {
		fake.ListRejectsExpand(true)
		defer fake.ListRejectsExpand(false)
		before := len(fake.Requests())
		got, err := client.MailboxSize(ctx, info)
		message := int64(len("abc") + len("<p>1234</p>") + 1000)
		if err != nil || got.Bytes != message+5_000+7_000+11_000 || got.Folders != 10 || got.Unsized != 0 {
			t.Fatalf("%+v %v", got, err)
		}
		var withExpand, without, sized int
		for _, r := range fake.Requests()[before:] {
			switch {
			case strings.HasSuffix(r.Path, "/mailFolders") || strings.HasSuffix(r.Path, "/childFolders"):
				if r.Query.Get("$expand") != "" {
					withExpand++
				} else {
					without++
				}
			case strings.Contains(r.Path, "/mailFolders/"):
				sized++
				if r.Query.Get("$expand") != expand {
					t.Fatalf("expand %q", r.Query.Get("$expand"))
				}
			}
		}
		// One refused list; the top level and two child lists without it.
		if withExpand != 1 || without != 3 || sized != 10 {
			t.Fatalf("lists with $expand %d, without %d, folders read alone %d", withExpand, without, sized)
		}
	})

	t.Run("a folder without its size: counted, the sum a lower bound", func(t *testing.T) {
		fake.Unsized(archive)
		got, err := client.MailboxSize(ctx, info)
		if err != nil || got.Unsized != 1 || got.Folders != 10 || got.Bytes != int64(len("abc")+len("<p>1234</p>")+1000)+7_000+11_000 {
			t.Fatalf("%+v %v", got, err)
		}
	})

	t.Run("folders in pages", func(t *testing.T) {
		paged := fakegraph.New(info)
		for i := range 150 {
			paged.AddFolder("", fmt.Sprintf("Klasör %d", i), false, 1)
		}
		got, err := paged.Graph().MailboxSize(ctx, info)
		if err != nil || got.Folders != 157 || got.Bytes != 150 {
			t.Fatalf("%+v %v", got, err)
		}
	})

	t.Run("more folders than a mailbox has: refused", func(t *testing.T) {
		huge := fakegraph.New(info)
		for i := range graph.MaxFolders {
			huge.AddFolder("", fmt.Sprintf("k%d", i), false, 0)
		}
		if _, err := huge.Graph().MailboxSize(ctx, info); !errors.Is(err, graph.ErrTooManyFolders) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("Graph refusing is an error", func(t *testing.T) {
		down := fakegraph.New(info)
		down.FailNextOn("/mailFolders", 1, 403, "ErrorAccessDenied", "")
		if _, err := down.Graph().MailboxSize(ctx, info); err == nil {
			t.Fatal("no error")
		}
	})
}
