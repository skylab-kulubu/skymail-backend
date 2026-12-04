// Package mailhtml makes a message's HTML body safe to show (SPEC §6.4,
// §6.6): an allow-list of elements, attributes and style properties; no
// script, event handler, form, frame or foreign content; links only to
// http, https and mailto addresses off SkyMail's own site; images only from
// the message's own attachments (cid:, through SkyMail) or, held back, from
// a remote address SkyMail fetches for the reader (the image proxy). The
// page shows the result in a sandboxed frame with its own policy: this is
// the first wall, not the only one.
package mailhtml

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/skylab-kulubu/skymail-backend/internal/hosts"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// OwnHosts are SkyMail's own sites: a link to them is dropped (a message
// must not drive the reader's session there).
var OwnHosts = []string{"mail.yildizskylab.com", "sandbox-mail.yildizskylab.com"}

// ClubDomain is the club's domain: an image from it or any of its hosts is
// dropped, never fetched.
const ClubDomain = hosts.ClubDomain

// MaxRemoteImages bounds the remote images of one message SkyMail fetches.
const MaxRemoteImages = 100

// RemoteImageAttribute holds the address of a remote image held back: the
// page puts it in src when the reader asks for the images (SPEC §6.4:
// remote images are off by default).
const RemoteImageAttribute = "data-skymail-remote-src"

// Options say where the images of a body come from.
type Options struct {
	// CID is the address of the attachment whose Content-ID is id (without
	// "cid:" and the angle brackets); false drops the image.
	CID func(id string) (string, bool)
	// RemoteImage is the address SkyMail serves the nth remote image of the
	// message at (the proxy); the original address never reaches the page.
	RemoteImage func(n int) string
	// Outgoing: the body is one a person sends (SPEC §7, ticket 15), not
	// one shown. The same allow-list applies; a remote image keeps its
	// http or https address (the recipient's client fetches it, SkyMail
	// does not), off SkyMail's own site. RemoteImage is not used.
	Outgoing bool
	// Signature: a signature (SPEC §7.2, ticket 17), limited HTML: bold,
	// italic, underline, links and lines only (signatureElements), no
	// attribute but a link's address, no image. Anything else keeps its
	// text.
	Signature bool
}

// signatureElements are the elements a signature keeps.
var signatureElements = map[atom.Atom]bool{
	atom.A: true, atom.B: true, atom.Strong: true, atom.I: true, atom.Em: true, atom.U: true,
	atom.Br: true, atom.P: true, atom.Div: true, atom.Span: true,
}

// Result is a safe body.
type Result struct {
	HTML string
	// RemoteImages are the remote addresses of the held-back images, in
	// the order of their numbers: what the proxy fetches.
	RemoteImages []string
}

// Elements whose content goes with them: scripts, styles, frames, forms'
// controls, foreign content (SVG, MathML) and the raw-text elements a
// re-parse could read differently.
var dropWithContent = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true,
	atom.Iframe: true, atom.Frame: true, atom.Frameset: true, atom.Object: true,
	atom.Embed: true, atom.Applet: true, atom.Svg: true, atom.Math: true,
	atom.Textarea: true, atom.Select: true, atom.Option: true, atom.Title: true,
	atom.Xmp: true, atom.Noembed: true, atom.Noframes: true, atom.Plaintext: true,
	atom.Head: true, atom.Meta: true, atom.Link: true, atom.Base: true,
	atom.Audio: true, atom.Video: true, atom.Source: true, atom.Track: true,
	atom.Canvas: true, atom.Map: true, atom.Area: true, atom.Input: true,
	atom.Button: true, atom.Dialog: true, atom.Slot: true, atom.Param: true,
}

// allowed are the elements kept, each with the attributes it may carry on
// top of the global ones. An element not listed is dropped and its content
// kept.
var allowed = map[atom.Atom][]string{
	atom.A: {"href"}, atom.Abbr: nil, atom.Address: nil, atom.Article: nil, atom.Aside: nil,
	atom.B: nil, atom.Bdi: nil, atom.Bdo: nil, atom.Big: nil, atom.Blockquote: nil, atom.Br: nil,
	atom.Caption: nil, atom.Center: nil, atom.Cite: nil, atom.Code: nil,
	atom.Col: {"span"}, atom.Colgroup: {"span"},
	atom.Dd: nil, atom.Del: nil, atom.Details: nil, atom.Dfn: nil, atom.Div: nil, atom.Dl: nil, atom.Dt: nil,
	atom.Em: nil, atom.Figcaption: nil, atom.Figure: nil, atom.Font: {"color", "face", "size"}, atom.Footer: nil,
	atom.H1: nil, atom.H2: nil, atom.H3: nil, atom.H4: nil, atom.H5: nil, atom.H6: nil, atom.Header: nil, atom.Hr: {"noshade"},
	atom.I: nil, atom.Img: {"src", "alt", "hspace", "vspace"}, atom.Ins: nil, atom.Kbd: nil,
	atom.Li: {"value", "type"}, atom.Main: nil, atom.Mark: nil, atom.Nav: nil,
	atom.Ol: {"start", "type", "reversed"}, atom.P: nil, atom.Pre: nil, atom.Q: nil,
	atom.S: nil, atom.Samp: nil, atom.Section: nil, atom.Small: nil, atom.Span: nil, atom.Strike: nil,
	atom.Strong: nil, atom.Sub: nil, atom.Summary: nil, atom.Sup: nil,
	atom.Table: {"border", "cellpadding", "cellspacing", "frame", "rules", "summary"},
	atom.Tbody: nil, atom.Td: {"colspan", "rowspan", "nowrap", "headers", "scope", "abbr"},
	atom.Tfoot: nil, atom.Th: {"colspan", "rowspan", "nowrap", "headers", "scope", "abbr"},
	atom.Thead: nil, atom.Time: {"datetime"}, atom.Tr: nil, atom.Tt: nil, atom.U: nil, atom.Ul: {"type"},
	atom.Var: nil, atom.Wbr: nil,
}

// globalAttributes may sit on any kept element. Event handlers, id, class,
// background, srcset and every other address-carrying attribute are not
// among them.
var globalAttributes = []string{"align", "valign", "width", "height", "bgcolor", "dir", "lang", "title", "style"}

// Attribute values that are a length, a colour or a word: no address, no
// markup.
var plainValue = regexp.MustCompile(`^[\p{L}\p{N}#%.,:;!'"\s+\-/()]*$`)

// Sanitize makes source safe with opts. It never fails: what it cannot keep
// safely it drops.
func Sanitize(source string, opts Options) Result {
	var out Result
	body := &html.Node{Type: html.ElementNode, DataAtom: atom.Body, Data: "body"}
	nodes, err := html.ParseFragment(strings.NewReader(source), body)
	if err != nil {
		return out
	}
	s := &sanitizer{opts: opts, result: &out}
	var b strings.Builder
	for _, n := range nodes {
		for _, kept := range s.node(n) {
			_ = html.Render(&b, kept)
		}
	}
	out.HTML = b.String()
	return out
}

type sanitizer struct {
	opts   Options
	result *Result
}

// node is n made safe: itself with its children made safe, its children
// alone (an element not allowed), or nothing.
func (s *sanitizer) node(n *html.Node) []*html.Node {
	switch n.Type {
	case html.TextNode:
		return []*html.Node{{Type: html.TextNode, Data: n.Data}}
	case html.ElementNode:
	default:
		// Comments, doctypes: dropped. A document node's children are kept.
		if n.Type == html.DocumentNode {
			return s.children(n)
		}
		return nil
	}
	if n.Namespace != "" || dropWithContent[n.DataAtom] {
		return nil
	}
	extra, ok := allowed[n.DataAtom]
	if !ok || n.DataAtom == 0 || (s.opts.Signature && !signatureElements[n.DataAtom]) {
		return s.children(n)
	}
	el := &html.Node{Type: html.ElementNode, DataAtom: n.DataAtom, Data: n.DataAtom.String()}
	for _, a := range n.Attr {
		if a.Namespace != "" {
			continue
		}
		name := strings.ToLower(a.Key)
		if (!contains(globalAttributes, name) && !contains(extra, name)) || (s.opts.Signature && name != "href") {
			continue
		}
		switch name {
		case "href":
			if u, ok := safeLink(a.Val); ok {
				el.Attr = append(el.Attr, html.Attribute{Key: "href", Val: u})
			}
		case "src":
			s.image(el, a.Val)
		case "style":
			if style := safeStyle(a.Val); style != "" {
				el.Attr = append(el.Attr, html.Attribute{Key: "style", Val: style})
			}
		case "alt", "title":
			// Text for the reader; rendering escapes it.
			if len(a.Val) <= 1000 {
				el.Attr = append(el.Attr, html.Attribute{Key: name, Val: a.Val})
			}
		default:
			if len(a.Val) <= 200 && plainValue.MatchString(a.Val) {
				el.Attr = append(el.Attr, html.Attribute{Key: name, Val: a.Val})
			}
		}
	}
	if n.DataAtom == atom.A {
		el.Attr = append(el.Attr,
			html.Attribute{Key: "target", Val: "_blank"},
			html.Attribute{Key: "rel", Val: "noopener noreferrer nofollow"})
	}
	for _, c := range s.children(n) {
		el.AppendChild(c)
	}
	return []*html.Node{el}
}

func (s *sanitizer) children(n *html.Node) []*html.Node {
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, s.node(c)...)
	}
	return out
}

// image gives el its source: an attachment (cid:) through SkyMail, or a
// remote image held back behind the proxy. Anything else (relative, same
// site, data:, javascript:) leaves it without one.
func (s *sanitizer) image(el *html.Node, raw string) {
	value := cleanURL(raw)
	if id, ok := cutPrefixFold(value, "cid:"); ok {
		id, err := url.PathUnescape(id)
		if err != nil {
			return
		}
		id = strings.Trim(strings.TrimSpace(id), "<>")
		if s.opts.CID == nil || id == "" {
			return
		}
		if src, ok := s.opts.CID(id); ok {
			el.Attr = append(el.Attr, html.Attribute{Key: "src", Val: src})
		}
		return
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return
	}
	host, ok := canonicalHost(u)
	if !ok {
		return
	}
	if s.opts.Outgoing {
		if !contains(OwnHosts, host) {
			el.Attr = append(el.Attr, html.Attribute{Key: "src", Val: u.String()})
		}
		return
	}
	if hosts.Club(host) {
		return
	}
	if s.opts.RemoteImage == nil || len(s.result.RemoteImages) >= MaxRemoteImages {
		return
	}
	n := len(s.result.RemoteImages)
	s.result.RemoteImages = append(s.result.RemoteImages, u.String())
	el.Attr = append(el.Attr, html.Attribute{Key: RemoteImageAttribute, Val: s.opts.RemoteImage(n)})
}

// RemoteImages are the remote images of source, as Sanitize numbers them.
func RemoteImages(source string) []string {
	return Sanitize(source, Options{RemoteImage: func(int) string { return "" }}).RemoteImages
}

// safeLink is a link the reader may follow: an absolute http or https
// address off SkyMail's own site, or mailto.
func safeLink(raw string) (string, bool) {
	value := cleanURL(raw)
	u, err := url.Parse(value)
	if err != nil {
		return "", false
	}
	switch u.Scheme {
	case "mailto":
		if u.Opaque == "" {
			return "", false
		}
		return u.String(), true
	case "http", "https":
		if u.Host == "" || u.User != nil {
			return "", false
		}
		host, ok := canonicalHost(u)
		if !ok || contains(OwnHosts, host) {
			return "", false
		}
		return u.String(), true
	}
	return "", false
}

// canonicalHost is u's host as DNS reads it (hosts.Canonical), written back
// into u in that form, port kept: what is compared is what is followed.
func canonicalHost(u *url.URL) (string, bool) {
	host, ok := hosts.Canonical(u.Hostname())
	if !ok {
		return "", false
	}
	if port := u.Port(); port != "" {
		u.Host = host + ":" + port
	} else {
		u.Host = host
	}
	return host, true
}

// cleanURL is an attribute's address as a browser reads it: the parser has
// decoded its entities; tabs and line breaks inside are ignored and
// surrounding spaces and controls trimmed (WHATWG URL). The scheme is
// lower-cased.
func cleanURL(raw string) string {
	value := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, raw)
	value = strings.TrimFunc(value, func(r rune) bool { return r <= ' ' })
	if strings.ContainsRune(value, '\\') {
		// A browser reads a backslash as a slash in a web address; Go's
		// parser does not. Such an address is not followed at all.
		return ""
	}
	if i := strings.IndexByte(value, ':'); i > 0 && !strings.ContainsAny(value[:i], "/?#") {
		value = strings.ToLower(value[:i]) + value[i:]
	}
	return value
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return "", false
}

// The style properties kept: text, colour, box and table layout. Nothing
// that loads (background, background-image, list-style-image, content,
// cursor, border-image), positions out of the flow, or hides behaviour.
var styleProperties = []string{
	"color", "background-color",
	"font", "font-family", "font-size", "font-style", "font-weight", "font-variant",
	"text-align", "text-decoration", "text-indent", "text-transform", "line-height",
	"letter-spacing", "word-spacing", "white-space", "vertical-align", "direction",
	"word-wrap", "overflow-wrap", "word-break", "text-overflow",
	"margin", "margin-top", "margin-right", "margin-bottom", "margin-left",
	"padding", "padding-top", "padding-right", "padding-bottom", "padding-left",
	"border", "border-top", "border-right", "border-bottom", "border-left",
	"border-color", "border-style", "border-width", "border-radius",
	"border-top-color", "border-right-color", "border-bottom-color", "border-left-color",
	"border-top-style", "border-right-style", "border-bottom-style", "border-left-style",
	"border-top-width", "border-right-width", "border-bottom-width", "border-left-width",
	"border-collapse", "border-spacing",
	"width", "height", "max-width", "min-width", "max-height", "min-height",
	"display", "list-style-type", "table-layout", "float", "clear",
}

// styleValue is a declaration's value: words, numbers, colours, quotes and
// the few functions below. No backslash (a CSS escape can spell url()), no
// comment, no markup.
var (
	styleValue    = regexp.MustCompile(`^[\p{L}\p{N}#%.,!'"\s+\-/()]*$`)
	styleFunction = regexp.MustCompile(`([A-Za-z-]*)\s*\(`)
	safeFunctions = []string{"rgb", "rgba", "hsl", "hsla", "calc"}
)

// safeStyle keeps the declarations of style that are on the list and carry
// a plain value.
func safeStyle(style string) string {
	var kept []string
	for _, decl := range strings.Split(style, ";") {
		name, value, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.TrimSpace(value)
		if !contains(styleProperties, name) || value == "" || len(value) > 200 || !styleValue.MatchString(value) {
			continue
		}
		if strings.Contains(value, "/*") || strings.Contains(value, "*/") {
			continue
		}
		safe := true
		for _, m := range styleFunction.FindAllStringSubmatch(value, -1) {
			if !contains(safeFunctions, strings.ToLower(m[1])) {
				safe = false
				break
			}
		}
		if safe {
			kept = append(kept, name+": "+value)
		}
	}
	return strings.Join(kept, "; ")
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
