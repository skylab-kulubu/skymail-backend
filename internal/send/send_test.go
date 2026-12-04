package send

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
)

const own = "kagan.kivanc@yildizskylab.com"

func message() Message {
	return Message{
		From:    own,
		To:      []Recipient{{Name: "Ayşe Yılmaz", Address: "ayse@example.com"}},
		Subject: "Sponsorluk",
		Body:    Body{ContentType: ContentHTML, Content: "<p>Merhaba</p>"},
	}
}

func code(err error) string {
	var app *apperrors.AppError
	if errors.As(err, &app) {
		return app.Code
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestFromIsOnlyTheCallersOwnAddress(t *testing.T) {
	for from, want := range map[string]string{
		own:                                  "",
		" KAGAN.Kivanc@YildizSkyLab.com ":    "",
		"":                                   "mail.bad_message",
		"ayse.yilmaz@yildizskylab.com":       "mail.from_not_allowed",
		"info@yildizskylab.com":              "mail.from_not_allowed",
		"kagan.kivanc+x@yildizskylab.com":    "mail.from_not_allowed",
		"Kağan <" + own + ">":                "mail.from_not_allowed",
		own + "\r\nBcc: x@example.com":       "mail.from_not_allowed",
		"kagan.kivanc@yildizskylab.com.evil": "mail.from_not_allowed",
	} {
		m := message()
		m.From = from
		_, err := Prepare(m, nil, own, DefaultLimits())
		if code(err) != want {
			t.Errorf("from %q: %v, want %q", from, err, want)
		}
	}
	// info@ and the function names, never from a person's send, even were
	// they "their own".
	for _, reserved := range []string{"info@yildizskylab.com", "postmaster@yildizskylab.com", "yk+x@yildizskylab.com", "INFO@yildizskylab.com"} {
		m := message()
		m.From = reserved
		if _, err := Prepare(m, nil, strings.ToLower(reserved), DefaultLimits()); code(err) != "mail.from_not_allowed" {
			t.Errorf("from %s as its own: %v", reserved, err)
		}
	}
	// No active address: nothing may be sent from.
	if _, err := Prepare(message(), nil, "", DefaultLimits()); code(err) != "mail.from_not_allowed" {
		t.Errorf("without an address: %v", err)
	}
}

func TestHeadersCannotBeInjected(t *testing.T) {
	for name, mutate := range map[string]func(*Message){
		"CRLF in the subject":      func(m *Message) { m.Subject = "Merhaba\r\nBcc: gizli@example.com" },
		"LF in the subject":        func(m *Message) { m.Subject = "Merhaba\nX-Evil: 1" },
		"CR in the subject":        func(m *Message) { m.Subject = "a\rb" },
		"NUL in the subject":       func(m *Message) { m.Subject = "a\x00b" },
		"U+2028 in the subject":    func(m *Message) { m.Subject = "a\u2028b" },
		"C1 NEL in the subject":    func(m *Message) { m.Subject = "a\u0085b" },
		"CRLF in a name":           func(m *Message) { m.To[0].Name = "Ayşe\r\nBcc: gizli@example.com" },
		"CRLF in an address":       func(m *Message) { m.To[0].Address = "ayse@example.com\r\nBcc: gizli@example.com" },
		"a display name in To":     func(m *Message) { m.To[0].Address = "Ayşe <ayse@example.com>" },
		"two addresses in one":     func(m *Message) { m.To[0].Address = "ayse@example.com, gizli@example.com" },
		"a group":                  func(m *Message) { m.To[0].Address = "liste: ayse@example.com;" },
		"no domain":                func(m *Message) { m.To[0].Address = "ayse" },
		"a dotless domain":         func(m *Message) { m.To[0].Address = "ayse@localhost" },
		"a long local part":        func(m *Message) { m.To[0].Address = strings.Repeat("a", 65) + "@example.com" },
		"a CRLF in Bcc":            func(m *Message) { m.Bcc = []Recipient{{Address: "x@example.com\r\nTo: y@example.com"}} },
		"a subject over the limit": func(m *Message) { m.Subject = strings.Repeat("ş", MaxSubject+1) },
	} {
		m := message()
		mutate(&m)
		_, err := Prepare(m, nil, own, DefaultLimits())
		if c := code(err); c != "mail.bad_subject" && c != "mail.bad_recipient" {
			t.Errorf("%s: %v", name, err)
		}
	}
	m := message()
	m.Subject = strings.Repeat("ş", MaxSubject)
	m.To[0].Name = "Ayşe \"Başkan\" Yılmaz, <YK>"
	if _, err := Prepare(m, nil, own, DefaultLimits()); err != nil {
		t.Errorf("a long Turkish subject and a name with quotes: %v", err)
	}
}

func TestRecipients(t *testing.T) {
	m := message()
	m.To = []Recipient{{Address: "a@example.com"}, {Address: "A@EXAMPLE.COM"}}
	m.Cc = []Recipient{{Address: "a@Example.com"}, {Address: "b@example.com"}}
	m.Bcc = []Recipient{{Address: "b@example.com"}, {Address: "c@example.com"}}
	p, err := Prepare(m, nil, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if p.Recipients != 3 || len(p.To) != 1 || len(p.Cc) != 1 || len(p.Bcc) != 1 || p.Cc[0].EmailAddress.Address != "b@example.com" {
		t.Fatalf("each address once, To before Cc before Bcc: %+v", p)
	}
	if p.To[0].EmailAddress.Address != "a@example.com" {
		t.Fatalf("the domain is lower-cased: %q", p.To[0].EmailAddress.Address)
	}
	if p.External != 3 {
		t.Fatalf("external recipients: %d", p.External)
	}

	// The mailbox's own addresses (info@, the club addresses) are not
	// outside the tenant: only the others count against its 24 hours.
	m = message()
	m.To = []Recipient{{Address: "ayse.yilmaz@YildizSkyLab.com"}, {Address: "a@example.com"}}
	m.Cc = []Recipient{{Address: "info@yildizskylab.com"}, {Address: "b@mail.yildizskylab.com"}}
	m.Bcc = []Recipient{{Address: "x@yildizskylab.com.example.com"}}
	p, err = Prepare(m, nil, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if p.Recipients != 5 || p.External != 3 {
		t.Fatalf("%d recipients, %d external", p.Recipients, p.External)
	}

	m = message()
	m.To = nil
	if _, err := Prepare(m, nil, own, DefaultLimits()); code(err) != "mail.no_recipients" {
		t.Errorf("no recipient: %v", err)
	}
	limits := DefaultLimits()
	limits.RecipientsPerMessage = 3
	m = message()
	m.To = []Recipient{{Address: "a@example.com"}, {Address: "b@example.com"}}
	m.Bcc = []Recipient{{Address: "c@example.com"}, {Address: "d@example.com"}}
	_, err = Prepare(m, nil, own, limits)
	var app *apperrors.AppError
	if !errors.As(err, &app) || app.Code != "mail.too_many_recipients" || app.Params["limit"] != 3 || app.Status != 400 {
		t.Errorf("4 recipients over 3: %v", err)
	}
}

func TestTheHTMLBodyGoesThroughTheAllowList(t *testing.T) {
	m := message()
	m.Body.Content = `<p onclick="alert(1)">Merhaba</p><script>alert(1)</script><a href="javascript:alert(1)">x</a>` +
		`<a href="/v1/me/trash/empty">göreli</a><a href="https://mail.yildizskylab.com/v1">site</a><a href="https://example.com/a">dış</a>` +
		`<img src="https://cdn.example.com/logo.png"><img src="cid:logo@x"><img src="data:image/png;base64,AAAA">` +
		`<img src="https://mail.yildizskylab.com/x.png"><iframe src="https://evil.example"></iframe>`
	p, err := Prepare(m, nil, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	got := p.Body.Content
	for _, bad := range []string{"<script", "alert(", "onclick", "javascript:", "/v1/me/trash", "mail.yildizskylab.com", "cid:", "data:", "<iframe", "evil.example"} {
		if strings.Contains(got, bad) {
			t.Errorf("kept %q: %s", bad, got)
		}
	}
	for _, good := range []string{"Merhaba", `href="https://example.com/a"`, `src="https://cdn.example.com/logo.png"`} {
		if !strings.Contains(got, good) {
			t.Errorf("lost %q: %s", good, got)
		}
	}
	if p.Body.ContentType != "html" {
		t.Fatal(p.Body.ContentType)
	}

	m.Body = Body{ContentType: ContentText, Content: "Satır 1\n<script>düz metin</script>\x00"}
	p, err = Prepare(m, nil, own, DefaultLimits())
	if err != nil || p.Body.ContentType != "text" || p.Body.Content != "Satır 1\n<script>düz metin</script>" {
		t.Fatalf("text: %+v %v", p.Body, err)
	}
	m.Body = Body{ContentType: "markdown"}
	if _, err := Prepare(m, nil, own, DefaultLimits()); code(err) != "mail.bad_message" {
		t.Errorf("a body type: %v", err)
	}
	m.Body = Body{ContentType: ContentHTML, Content: strings.Repeat("a", MaxBody+1)}
	if _, err := Prepare(m, nil, own, DefaultLimits()); code(err) != "mail.body_too_large" {
		t.Errorf("a long body: %v", err)
	}
	m = message()
	m.Importance = "urgent"
	if _, err := Prepare(m, nil, own, DefaultLimits()); code(err) != "mail.bad_message" {
		t.Errorf("importance: %v", err)
	}
}

func TestAttachments(t *testing.T) {
	pdf := []byte("%PDF-1.7 rapor")
	for name, f := range map[string]File{
		"exe":               {Name: "kurulum.exe", Data: []byte("x")},
		"EXE":               {Name: "KURULUM.EXE", Data: []byte("x")},
		"double":            {Name: "fatura.pdf.exe", Data: []byte("x")},
		"trailing dot":      {Name: "fatura.exe.", Data: []byte("x")},
		"trailing space":    {Name: "fatura.exe ", Data: []byte("x")},
		"bidi":              {Name: "fatura\u202efdp.exe", Data: []byte("x")},
		"script":            {Name: "betik.js", Data: []byte("x")},
		"powershell":        {Name: "a.ps1", Data: []byte("x")},
		"shortcut":          {Name: "a.lnk", Data: []byte("x")},
		"disk image":        {Name: "a.iso", Data: []byte("x")},
		"macro":             {Name: "a.docm", Data: []byte("x")},
		"a program as .pdf": {Name: "rapor.pdf", Data: []byte("MZ\x90\x00")},
		"ELF as .txt":       {Name: "not.txt", Data: []byte("\x7fELF\x02")},
		"Mach-O":            {Name: "a.bin", Data: []byte{0xcf, 0xfa, 0xed, 0xfe, 7}},
		"an NTFS stream":    {Name: "rapor.pdf:gizli.exe", Data: []byte("x")},
	} {
		m := message()
		if _, err := Prepare(m, []File{{Name: "ok.pdf", Data: pdf}, f}, own, DefaultLimits()); code(err) != "mail.attachment_blocked" {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, raw := range map[string]string{"empty": "", "only controls": "\u202e\u200b", "dots": "...", "too long": strings.Repeat("a", MaxFileName+1)} {
		if _, err := Prepare(message(), []File{{Name: raw, Data: pdf}}, own, DefaultLimits()); code(err) != "mail.bad_attachment" {
			t.Errorf("name %s: %v", name, err)
		}
	}

	p, err := Prepare(message(), []File{
		{Name: "C:\\Users\\a\\Desktop\\rapor\u200e.pdf", ContentType: "application/pdf; name=\"x.exe\"", Data: pdf},
		{Name: "../../etc/notlar.txt", ContentType: "text/plain\r\nX-Evil: 1", Data: []byte("not")},
		{Name: "veri", ContentType: "", Data: []byte{1, 2}},
		{Name: "ek.pdf", ContentType: "multipart/mixed; boundary=x", Data: pdf},
		{Name: "ileti.txt", ContentType: "message/rfc822", Data: []byte("x")},
		{Name: "kutu", ContentType: "message/partial", Data: []byte("x")},
		{Name: "Toplantı: notlar.pdf", Data: []byte("x")},
	}, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	want := []File{
		{Name: "rapor.pdf", ContentType: "application/pdf"},
		{Name: "notlar.txt", ContentType: "text/plain"},
		{Name: "veri", ContentType: "application/octet-stream"},
		{Name: "ek.pdf", ContentType: "application/pdf"},
		{Name: "ileti.txt", ContentType: "text/plain"},
		{Name: "kutu", ContentType: "application/octet-stream"},
		{Name: "Toplantı_ notlar.pdf", ContentType: "application/pdf"},
	}
	for i, w := range want {
		if p.Files[i].Name != w.Name || p.Files[i].ContentType != w.ContentType {
			t.Errorf("file %d: %q %q, want %q %q", i, p.Files[i].Name, p.Files[i].ContentType, w.Name, w.ContentType)
		}
	}
	if p.AttachmentSum != int64(2*len(pdf)+8) {
		t.Fatalf("sum %d", p.AttachmentSum)
	}

	// What goes to Graph: the body and subject as they are, an attachment
	// under 3 MB in base64 (4 bytes for every 3, padded), one of 3 MB and
	// more as it is (an upload session).
	m := message()
	under, at := make([]byte, graph.DirectAttachmentLimit-1), make([]byte, graph.DirectAttachmentLimit)
	p, err = Prepare(m, []File{{Name: "a.txt", Data: []byte("a")}, {Name: "b.txt", Data: []byte("abcd")}, {Name: "c.txt", Data: under}, {Name: "d.txt", Data: at}}, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	text := int64(len(p.Body.Content) + len(p.Subject))
	if want := text + 4 + 8 + 4*int64((len(under)+2)/3) + int64(len(at)); p.Outgoing != want || p.Size != text+5+int64(len(under)+len(at)) {
		t.Fatalf("outgoing %d, want %d; size %d", p.Outgoing, want, p.Size)
	}
	// The most one message sends: 25 MB in attachments under 3 MB.
	most := make([]File, 0, MaxAttachments)
	for left := MaxMessageSize - len(m.Body.Content) - len(m.Subject); left > 0; {
		n := min(left, graph.DirectAttachmentLimit-1)
		most = append(most, File{Name: "a.txt", Data: make([]byte, n)})
		left -= n
	}
	if p, err = Prepare(m, most, own, DefaultLimits()); err != nil || p.Outgoing > MaxOutgoingSize || p.Outgoing <= MaxMessageSize {
		t.Fatalf("outgoing %d of at most %d: %v", p.Outgoing, MaxOutgoingSize, err)
	}
	if MinMB != 34 || MinMB<<20 < MaxOutgoingSize || MaxMailboxMB >= 150 {
		t.Fatalf("MB settings from %d to %d", MinMB, MaxMailboxMB)
	}

	// 25 MB in all, body included.
	big := bytes.Repeat([]byte{'a'}, MaxMessageSize-100)
	if _, err := Prepare(message(), []File{{Name: "a.txt", Data: big}}, own, DefaultLimits()); err != nil {
		t.Errorf("just under 25 MB: %v", err)
	}
	if _, err := Prepare(message(), []File{{Name: "a.txt", Data: big}, {Name: "b.txt", Data: make([]byte, 200)}}, own, DefaultLimits()); code(err) != "mail.too_large" {
		t.Errorf("over 25 MB: %v", err)
	}
	many := make([]File, MaxAttachments+1)
	for i := range many {
		many[i] = File{Name: "a.txt", Data: []byte("a")}
	}
	if _, err := Prepare(message(), many, own, DefaultLimits()); code(err) != "mail.too_many_attachments" {
		t.Errorf("26 attachments: %v", err)
	}
}

func TestTheHashIsTheRequest(t *testing.T) {
	files := []File{{Name: "a.txt", Data: []byte("a")}}
	a, err := Prepare(message(), files, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Prepare(message(), []File{{Name: "a.txt", Data: []byte("a")}}, own, DefaultLimits())
	if !bytes.Equal(a.Hash, b.Hash) || len(a.Hash) != 32 {
		t.Fatal("the same request hashes alike")
	}
	for name, change := range map[string]func(*Message, []File) []File{
		"subject":    func(m *Message, f []File) []File { m.Subject += "!"; return f },
		"body":       func(m *Message, f []File) []File { m.Body.Content += "x"; return f },
		"bcc":        func(m *Message, f []File) []File { m.Bcc = []Recipient{{Address: "x@example.com"}}; return f },
		"attachment": func(m *Message, _ []File) []File { return []File{{Name: "a.txt", Data: []byte("b")}} },
	} {
		m := message()
		f := change(&m, []File{{Name: "a.txt", Data: []byte("a")}})
		c, err := Prepare(m, f, own, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(a.Hash, c.Hash) {
			t.Errorf("another %s hashes alike", name)
		}
	}
}

func TestKeysAndLimits(t *testing.T) {
	for key, ok := range map[string]bool{
		"6f0e5c9a-1b2c-4d3e-8f90-a1b2c3d4e5f6": true, "a": true, "": false, "a b": false,
		"ş": false, strings.Repeat("a", 255): true, strings.Repeat("a", 256): false, "a\r\n": false,
	} {
		if ValidKey(key) != ok {
			t.Errorf("key %q: %v", key, !ok)
		}
	}
	l, err := LimitsFromEnv(func(string) string { return "" })
	if err != nil || l != (Limits{MessagesPerMinute: 10, RecipientsPerDay: 300, RecipientsPerMessage: 100, BytesPerFiveMinutes: 50 << 20,
		Mailbox: MailboxLimits{MessagesPerMinute: 25, RecipientsPerDay: 8000, ExternalRecipientsPerDay: 800, BytesPerFiveMinutes: 120 << 20}}) {
		t.Fatalf("defaults: %+v %v", l, err)
	}
	env := map[string]string{EnvMessagesPerMinute: "5", EnvRecipientsPerDay: "50", EnvRecipientsPerMessage: "20", EnvMBPerFiveMinutes: "34",
		EnvMailboxMessagesPerMinute: "30", EnvMailboxRecipientsPerDay: "10000", EnvMailboxExternalRecipientsPerDay: "1000", EnvMailboxMBPerFiveMinutes: "140"}
	l, err = LimitsFromEnv(func(k string) string { return env[k] })
	if err != nil || l != (Limits{5, 50, 20, 34 << 20, MailboxLimits{30, 10000, 1000, 140 << 20}}) {
		t.Fatalf("set: %+v %v", l, err)
	}
	for _, bad := range []map[string]string{
		{EnvMessagesPerMinute: "0"}, {EnvMessagesPerMinute: "31"}, {EnvRecipientsPerDay: "x"},
		{EnvRecipientsPerMessage: "501"}, {EnvRecipientsPerDay: "50", EnvRecipientsPerMessage: "60"},
		// A message of 25 MB as it goes (33.3 MB) must fit a person's 5
		// minutes, and Graph takes 150 MB a mailbox, the JSON around too.
		{EnvMBPerFiveMinutes: "33"}, {EnvMBPerFiveMinutes: "141"}, {EnvMailboxMBPerFiveMinutes: "33"}, {EnvMailboxMBPerFiveMinutes: "141"},
		{EnvMailboxMessagesPerMinute: "0"}, {EnvMailboxMessagesPerMinute: "31"},
		{EnvMailboxRecipientsPerDay: "10001"}, {EnvMailboxRecipientsPerDay: "0"},
		{EnvMailboxExternalRecipientsPerDay: "10001"}, {EnvMailboxExternalRecipientsPerDay: "0"},
		// A person's share is never more than the mailbox's.
		{EnvMBPerFiveMinutes: "100", EnvMailboxMBPerFiveMinutes: "90"},
		{EnvRecipientsPerDay: "9000"},
		// External recipients are some of the recipients.
		{EnvMailboxExternalRecipientsPerDay: "9000"},
		// A message to its most recipients must fit the mailbox's day.
		{EnvMailboxExternalRecipientsPerDay: "99"},
	} {
		if _, err := LimitsFromEnv(func(k string) string { return bad[k] }); err == nil {
			t.Errorf("%v was taken", bad)
		}
	}
}

func TestTheDisplayNameIsTheCallersOwn(t *testing.T) {
	for name, want := range map[string]string{
		" Kağan Kıvanç ":               "Kağan Kıvanç",
		"":                             "",
		"info@yildizskylab.com":        "",
		"Kağan\r\nBcc: x@example.com":  "",
		"info\uff20yildizskylab.com":   "",
		"info\ufe6byildizskylab.com":   "",
		"Kağan <info>":                 "",
		"\"Başkan\"":                   "",
		"=?utf-8?b?aW5mb0B4?=":         "",
		strings.Repeat("a", MaxName+1): "",
	} {
		if got := displayName(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}

func TestWindows(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	items := []use{{now.Add(-50 * time.Second), 2}, {now.Add(-30 * time.Second), 3}, {now.Add(-10 * time.Second), 1}}
	for _, c := range []struct {
		add  int64
		fits bool
		wait time.Duration
	}{
		{0, true, 0},
		{2, true, 0},                 // 6 of 8 used: 2 more fit
		{3, false, 10 * time.Second}, // the first must leave the minute
		{5, false, 30 * time.Second}, // the first two
		{7, false, 30 * time.Second}, // the first two: 1 + 7
		{9, false, time.Minute},      // never within the window: a whole one
		{8, false, 50 * time.Second}, // all three: exactly the limit
	} {
		wait, fits := fit(items, c.add, 8, time.Minute, now)
		if fits != c.fits || wait != c.wait {
			t.Errorf("%d more: fits %v in %s, want %v in %s", c.add, fits, wait, c.fits, c.wait)
		}
	}
	if _, fits := fit(nil, 8, 8, time.Minute, now); !fits {
		t.Error("an empty window holds the limit")
	}
}
