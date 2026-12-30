package send

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/graph"
)

const mailbox = "info@yildizskylab.com"

func rcpt(addresses ...string) []graph.Recipient {
	out := []graph.Recipient{}
	for _, a := range addresses {
		out = append(out, graph.Recipient{EmailAddress: graph.EmailAddress{Address: a}})
	}
	return out
}

func addressesOf(list []Recipient) string {
	var out []string
	for _, r := range list {
		out = append(out, r.Address)
	}
	return strings.Join(out, ",")
}

func TestDefaults(t *testing.T) {
	subject := "Teklif"
	o := graph.Message{
		Subject:      &subject,
		From:         &graph.Recipient{EmailAddress: graph.EmailAddress{Name: "Sponsor", Address: "sponsor@example.com"}},
		ToRecipients: rcpt(own, "KAGAN.KIVANC+yk@yildizskylab.com", mailbox, "ayse.yilmaz@yildizskylab.com", "x@example.com"),
		CcRecipients: rcpt("Info@YildizSkyLab.com", "y@example.com", "x@example.com", "kötü adres"),
	}
	for _, c := range []struct {
		kind, to, cc, subject string
	}{
		{graph.Reply, "sponsor@example.com", "", "RE: Teklif"},
		// The other club addresses stay (people of the conversation); own
		// and info@ go, plus tags too; each once; an address SkyMail would
		// not send to is left out.
		{graph.ReplyAll, "sponsor@example.com,ayse.yilmaz@yildizskylab.com,x@example.com", "y@example.com", "RE: Teklif"},
		{graph.Forward, "", "", "FW: Teklif"},
	} {
		to, cc, s := Defaults(c.kind, o, own, mailbox)
		if addressesOf(to) != c.to || addressesOf(cc) != c.cc || s != c.subject || to == nil || cc == nil {
			t.Errorf("%s: to %s, cc %s, %q", c.kind, addressesOf(to), addressesOf(cc), s)
		}
	}
	if to, _, _ := Defaults(graph.Reply, o, own, mailbox); to[0].Name != "Sponsor" {
		t.Errorf("the name goes too: %+v", to)
	}
	// Reply-To over From.
	o.ReplyTo = rcpt("yanit@example.com")
	if to, _, _ := Defaults(graph.Reply, o, own, mailbox); addressesOf(to) != "yanit@example.com" {
		t.Errorf("Reply-To: %s", addressesOf(to))
	}
	// A Reply-To of one's own or of info@: to who wrote it, never to the
	// others the message went to.
	for _, replyTo := range []string{own, "Kagan.Kivanc+x@yildizskylab.com", mailbox} {
		o.ReplyTo = rcpt(replyTo)
		if to, _, _ := Defaults(graph.Reply, o, own, mailbox); addressesOf(to) != "sponsor@example.com" {
			t.Errorf("Reply-To %s: %s", replyTo, addressesOf(to))
		}
		if to, cc, _ := Defaults(graph.ReplyAll, o, own, mailbox); addressesOf(to) != "sponsor@example.com,ayse.yilmaz@yildizskylab.com,x@example.com" ||
			addressesOf(cc) != "y@example.com" {
			t.Errorf("Reply-To %s, to all: %s; %s", replyTo, addressesOf(to), addressesOf(cc))
		}
	}
	// From info@ (YK wrote to the person as info@): the answer goes to info@,
	// once, a reply to all's too; with a Reply-To of one's own as well. A
	// Reply-To of someone else's is followed, info@ a recipient then.
	o.From = &graph.Recipient{EmailAddress: graph.EmailAddress{Name: "SKY LAB", Address: "Info@yildizskylab.com"}}
	for _, c := range []struct{ replyTo, reply, all string }{
		{"", "Info@yildizskylab.com", "Info@yildizskylab.com,ayse.yilmaz@yildizskylab.com,x@example.com"},
		{own, "Info@yildizskylab.com", "Info@yildizskylab.com,ayse.yilmaz@yildizskylab.com,x@example.com"},
		{mailbox, mailbox, mailbox + ",ayse.yilmaz@yildizskylab.com,x@example.com"},
		{"yanit@example.com", "yanit@example.com", "yanit@example.com,ayse.yilmaz@yildizskylab.com,x@example.com"},
	} {
		o.ReplyTo = nil
		if c.replyTo != "" {
			o.ReplyTo = rcpt(c.replyTo)
		}
		if to, _, _ := Defaults(graph.Reply, o, own, mailbox); addressesOf(to) != c.reply {
			t.Errorf("from info@, Reply-To %q: %s", c.replyTo, addressesOf(to))
		}
		if to, cc, _ := Defaults(graph.ReplyAll, o, own, mailbox); addressesOf(to) != c.all || addressesOf(cc) != "y@example.com" {
			t.Errorf("from info@, Reply-To %q, to all: %s; %s", c.replyTo, addressesOf(to), addressesOf(cc))
		}
	}
	// As info@ itself, its own message: to whom it went, never back to info@.
	o.ReplyTo = nil
	if to, _, _ := Defaults(graph.Reply, o, mailbox, mailbox); addressesOf(to) != own+",ayse.yilmaz@yildizskylab.com,x@example.com" {
		t.Errorf("info@ answers its own: %s", addressesOf(to))
	}
	if to, cc, _ := Defaults(graph.ReplyAll, o, mailbox, mailbox); strings.Contains(strings.ToLower(addressesOf(to)+addressesOf(cc)), mailbox) {
		t.Errorf("info@ answers its own, to all: %s; %s", addressesOf(to), addressesOf(cc))
	}
	// One's own message: to whom it went.
	o.ReplyTo, o.From = nil, &graph.Recipient{EmailAddress: graph.EmailAddress{Address: own}}
	if to, _, _ := Defaults(graph.Reply, o, own, mailbox); addressesOf(to) != "ayse.yilmaz@yildizskylab.com,x@example.com" {
		t.Errorf("one's own: %s", addressesOf(to))
	}
	// A subject that has its prefix keeps it; one too long is cut.
	for _, c := range []struct{ kind, in, want string }{
		{graph.Reply, "Re: Teklif", "Re: Teklif"},
		{graph.ReplyAll, "RE:Teklif", "RE:Teklif"},
		{graph.Forward, "Fwd: Teklif", "Fwd: Teklif"},
		{graph.Forward, "RE: Teklif", "FW: RE: Teklif"},
		{graph.Reply, "", "RE: "},
	} {
		in := c.in
		o.Subject = &in
		if _, _, s := Defaults(c.kind, o, own, mailbox); s != c.want {
			t.Errorf("%s %q: %q", c.kind, c.in, s)
		}
	}
	long := strings.Repeat("ş", MaxSubject)
	o.Subject = &long
	if _, _, s := Defaults(graph.Reply, o, own, mailbox); len([]rune(s)) != MaxSubject {
		t.Errorf("a long subject: %d", len([]rune(s)))
	}
}

func TestMerge(t *testing.T) {
	d := Compose{From: own, To: []Recipient{{Address: "a@example.com"}}, Cc: []Recipient{{Address: "b@example.com"}}, Subject: "RE: x"}
	m := ResponseMessage{Body: Body{Content: "<p>ok</p>"}}.Merge(d)
	if m.From != own || addressesOf(m.To) != "a@example.com" || addressesOf(m.Cc) != "b@example.com" || len(m.Bcc) != 0 || m.Subject != "RE: x" {
		t.Fatalf("defaults: %+v", m)
	}
	empty, other := []Recipient{}, "Başka"
	m = ResponseMessage{From: "x@yildizskylab.com", To: &[]Recipient{{Address: "c@example.com"}}, Cc: &empty,
		Bcc: &[]Recipient{{Address: "d@example.com"}}, Subject: &other}.Merge(d)
	if m.From != "x@yildizskylab.com" || addressesOf(m.To) != "c@example.com" || len(m.Cc) != 0 || addressesOf(m.Bcc) != "d@example.com" || m.Subject != "Başka" {
		t.Fatalf("given: %+v", m)
	}
}

func TestCarry(t *testing.T) {
	all := []graph.Attachment{
		{ODataType: graph.FileAttachmentType, ID: "a1", Name: "rapor.pdf", ContentType: "application/pdf", Size: 1000},
		{ODataType: graph.FileAttachmentType, ID: "a2", Name: "logo.png", ContentType: "image/png", Size: 10, IsInline: true},
		{ODataType: "#microsoft.graph.itemAttachment", ID: "a3", Name: "ileti", Size: 100},
		{ODataType: graph.FileAttachmentType, ID: "a4", Name: "fatura\u202eexe.pdf", ContentType: "multipart/mixed", Size: 20},
	}
	if c := Carryable(all); len(c) != 2 || c[0].ID != "a1" || c[1].Name != "faturaexe.pdf" || c[1].ContentType != "application/pdf" {
		t.Fatalf("carryable: %+v", c)
	}
	p, err := Prepare(message(), []File{{Name: "not.txt", Data: []byte("not")}}, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	q, carried, err := Carry(p, all, nil)
	if err != nil || len(carried) != 2 || carried[1].Name != "faturaexe.pdf" || q.Size != p.Size+1020 || q.Outgoing != p.Outgoing+4*334+4*7 || carried[0].ContentBytes != nil {
		t.Fatalf("by default: %+v %v", carried, err)
	}
	if _, carried, err = Carry(p, all, &[]string{"a2", "a2"}); err != nil || len(carried) != 1 {
		t.Fatalf("an inline one asked for: %+v %v", carried, err)
	}
	if _, carried, err = Carry(p, all, &[]string{}); err != nil || len(carried) != 0 {
		t.Fatalf("none: %+v %v", carried, err)
	}
	for id, want := range map[string]string{"yok": "mail.bad_attachment", "a3": "mail.bad_attachment"} {
		if _, _, err := Carry(p, all, &[]string{id}); code(err) != want {
			t.Errorf("%s: %v", id, err)
		}
	}
	blocked := append(all, graph.Attachment{ID: "a5", Name: "kurulum.EXE", Size: 5})
	if _, _, err := Carry(p, blocked, nil); code(err) != "mail.attachment_blocked" {
		t.Errorf("a program: %v", err)
	}
	big := []graph.Attachment{{ID: "b", Name: "b.bin", Size: MaxMessageSize}}
	if _, _, err := Carry(p, big, nil); code(err) != "mail.too_large" {
		t.Errorf("too large: %v", err)
	}
	var many []graph.Attachment
	for i := range MaxAttachments {
		many = append(many, graph.Attachment{ID: string(rune('a' + i)), Name: "x.txt", Size: 1})
	}
	if _, _, err := Carry(p, many, nil); code(err) != "mail.too_many_attachments" {
		t.Errorf("too many with the caller's own: %v", err)
	}
}

func TestAResponsesHashSaysWhatItAnswers(t *testing.T) {
	p, err := Prepare(message(), nil, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	reply := Response{Kind: graph.Reply, Original: "m1", Quote: true}
	base := p.For(reply).Hash
	if bytes.Equal(base, p.Hash) {
		t.Fatal("a reply hashes as a new message")
	}
	if !bytes.Equal(p.For(reply).Hash, base) {
		t.Fatal("the same reply hashes alike")
	}
	for name, r := range map[string]Response{
		"another message":  {Kind: graph.Reply, Original: "m2", Quote: true},
		"to all":           {Kind: graph.ReplyAll, Original: "m1", Quote: true},
		"without a quote":  {Kind: graph.Reply, Original: "m1"},
		"carrying another": {Kind: graph.Forward, Original: "m1", Quote: true, Carried: []graph.Attachment{{ID: "a1"}}},
	} {
		if bytes.Equal(p.For(r).Hash, base) {
			t.Errorf("%s hashes alike", name)
		}
	}
}

func TestQuoted(t *testing.T) {
	subject := "Teklif <1>"
	sent := time.Date(2026, 12, 3, 11, 5, 0, 0, time.UTC)
	o := graph.Message{
		Subject:       &subject,
		SentDateTime:  &sent,
		From:          &graph.Recipient{EmailAddress: graph.EmailAddress{Name: "Kağan <K>", Address: own}},
		ToRecipients:  rcpt("a@example.com", "b@example.com"),
		CcRecipients:  rcpt("c@example.com"),
		BccRecipients: rcpt("gizli@example.com"),
	}
	body := &graph.ItemBody{ContentType: "html", Content: `<p onclick="x()">Asıl <b>metin</b><script>alert(1)</script><img src="cid:logo"><img src="https://example.com/a.png"></p>`}
	q := QuoteOf(o, body)
	b := Quoted(graph.ItemBody{ContentType: "html", Content: "<p>Teşekkürler</p>"}, q)
	for _, want := range []string{"<b>Kimden:</b> Kağan &lt;K&gt; &lt;" + own + "&gt;", "<b>Gönderildi:</b> 3 Aralık 2026 Perşembe 14:05",
		"<b>Kime:</b> a@example.com; b@example.com", "<b>Bilgi:</b> c@example.com", "<b>Konu:</b> Teklif &lt;1&gt;", "<b>metin</b>", "https://example.com/a.png"} {
		if !strings.Contains(b.Content, want) {
			t.Errorf("no %q in %s", want, b.Content)
		}
	}
	// The original's Bcc is never quoted, nor anything unsafe of its body.
	if b.ContentType != "html" || !strings.HasPrefix(b.Content, "<p>Teşekkürler</p>") || strings.Contains(b.Content, "gizli") ||
		strings.Contains(b.Content, "Bcc") || strings.Contains(b.Content, "Gizli") ||
		strings.Contains(b.Content, "script") || strings.Contains(b.Content, "onclick") || strings.Contains(b.Content, "cid:") {
		t.Fatalf("%s", b.Content)
	}
	b = Quoted(graph.ItemBody{ContentType: "text", Content: "Satır 1\n<b>değil</b>"}, QuoteOf(graph.Message{}, &graph.ItemBody{ContentType: "text", Content: "> eski <x>"}))
	if !strings.Contains(b.Content, "Satır 1\n&lt;b&gt;değil&lt;/b&gt;") || !strings.Contains(b.Content, "&gt; eski &lt;x&gt;") || strings.Contains(b.Content, "<b>değil") {
		t.Fatalf("text: %s", b.Content)
	}
	// A saved draft's body as info@ has it (ticket 24): a whole document,
	// the quote at the end of its body.
	doc := `<html><head><meta charset="utf-8"></head><body dir="ltr"><p>İyi günler</p></BODY></html>`
	if b := Quoted(graph.ItemBody{ContentType: "html", Content: doc}, "<hr>Q"); b.Content != `<html><head><meta charset="utf-8"></head><body dir="ltr"><p>İyi günler</p><hr>Q</BODY></html>` {
		t.Fatalf("a document: %s", b.Content)
	}
	if got := lastBodyEnd("<p>İ</p></body></body x>"); got != len("<p>İ</p></body>") || lastBodyEnd("<bod") != -1 || lastBodyEnd("") != -1 {
		t.Fatalf("lastBodyEnd: %d", got)
	}
	huge := &graph.ItemBody{ContentType: "html", Content: "<p>" + strings.Repeat("a", maxQuote+1) + "</p>"}
	for name, body := range map[string]*graph.ItemBody{"too long to quote": huge, "too long to read": nil} {
		if q := QuoteOf(o, body); len(q) > 1000 || !strings.Contains(q, "alıntılanmadı") || !strings.Contains(q, "Kimden") {
			t.Errorf("%s: %d", name, len(q))
		}
	}
}

func TestAQuoteCountsInTheMessagesSize(t *testing.T) {
	p, err := Prepare(message(), nil, own, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	body := &graph.ItemBody{ContentType: "html", Content: "<p>" + strings.Repeat("a", 1000) + "</p>"}
	got, r, err := WithQuote(p, Response{Kind: graph.Reply, Original: "m1", Quote: true}, graph.Message{}, body)
	if err != nil || got.Size <= p.Size+1000 || got.Size != p.Size+int64(len(r.quoted)) || got.Outgoing != p.Outgoing+int64(len(r.quoted)) ||
		!bytes.Equal(got.Hash, p.Hash) {
		t.Fatalf("%d after %d: %v", got.Size, p.Size, err)
	}
	if got, _, err := WithQuote(p, Response{Kind: graph.Reply, Original: "m1"}, graph.Message{}, body); err != nil || got.Size != p.Size {
		t.Fatalf("without the quote: %d %v", got.Size, err)
	}
	p.Size = MaxMessageSize - 10
	if _, _, err := WithQuote(p, Response{Kind: graph.Reply, Original: "m1", Quote: true}, graph.Message{}, body); code(err) != "mail.too_large" {
		t.Fatalf("past 25 MB: %v", err)
	}
}
