package mailhtml_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/mailhtml"
)

var opts = mailhtml.Options{
	CID: func(id string) (string, bool) {
		if id == "logo@x" {
			return "/v1/me/messages/7/attachments/att-1?inline=1", true
		}
		return "", false
	},
	RemoteImage: func(n int) string { return fmt.Sprintf("/v1/me/messages/7/remote-images/%d", n) },
}

func sanitize(source string) mailhtml.Result { return mailhtml.Sanitize(source, opts) }

// lacks fails when the safe body still has any of bad (case-insensitive).
func lacks(t *testing.T, source string, bad ...string) string {
	t.Helper()
	got := sanitize(source).HTML
	for _, b := range bad {
		if strings.Contains(strings.ToLower(got), strings.ToLower(b)) {
			t.Errorf("%q\nkept %q:\n%s", source, b, got)
		}
	}
	return got
}

func TestScriptsAndEventHandlersGo(t *testing.T) {
	for _, source := range []string{
		`<p>a</p><script>alert(1)</script>`,
		`<SCRIPT src="https://evil.example/x.js"></SCRIPT>`,
		`<p onclick="alert(1)" onmouseover=alert(1)>a</p>`,
		`<img src=x onerror=alert(1)>`,
		`<svg><script>alert(1)</script><a xlink:href="javascript:alert(1)">x</a></svg>`,
		`<math><mtext><img src=x onerror=alert(1)></mtext></math>`,
		`<iframe srcdoc="<script>alert(1)</script>"></iframe>`,
		`<object data="https://evil.example/x.swf"></object><embed src="https://evil.example/x">`,
		`<form action="https://evil.example"><input name=p><button formaction="https://evil.example">ok</button></form>`,
		`<style>body{background:url(https://evil.example/x)}</style><p>a</p>`,
		`<noscript><img src=x onerror=alert(1)></noscript>`,
		`<template><script>alert(1)</script></template>`,
		`<meta http-equiv="refresh" content="0;url=https://evil.example"><base href="https://evil.example/">`,
		`<details open ontoggle=alert(1)>a</details>`,
		`<a href="#" style="x:expression(alert(1))">a</a>`,
	} {
		lacks(t, source, "<script", "alert(", "onerror", "onclick", "onmouseover", "ontoggle", "<svg", "<math", "<iframe",
			"<object", "<embed", "<form", "<input", "<button", "formaction", "<style", "<meta", "<base", "evil.example", "expression")
	}
}

func TestJavascriptAndOtherSchemesGo(t *testing.T) {
	for _, source := range []string{
		`<a href="javascript:alert(1)">a</a>`,
		`<a href="JaVaScRiPt:alert(1)">a</a>`,
		`<a href=" &#x6A;avascript:alert(1)">a</a>`,
		"<a href=\"java\tscript:alert(1)\">a</a>",
		`<a href="jav&#x09;ascript:alert(1)">a</a>`,
		`<a href="vbscript:msgbox(1)">a</a>`,
		`<a href="data:text/html,<script>alert(1)</script>">a</a>`,
		`<img src="javascript:alert(1)">`,
		`<img src="data:image/svg+xml,<svg onload=alert(1)>">`,
	} {
		got := lacks(t, source, "javascript", "vbscript", "data:", "alert(")
		if strings.Contains(got, "href=") && !strings.Contains(got, `href="mailto:`) {
			t.Errorf("%q kept a link: %s", source, got)
		}
	}
}

func TestRelativeAndSameSiteAddressesGo(t *testing.T) {
	for _, source := range []string{
		`<a href="/v1/me/messages/1/trash">a</a>`,
		`<a href="trash">a</a>`,
		`<a href="//mail.yildizskylab.com/v1/me">a</a>`,
		`<a href="https://mail.yildizskylab.com/v1/me">a</a>`,
		`<a href="https://MAIL.yildizskylab.com:443/x">a</a>`,
		`<a href="https://sandbox-mail.yildizskylab.com/x">a</a>`,
		`<a href="https://evil.example\@mail.yildizskylab.com/">a</a>`,
		`<img src="/v1/me/messages/1/attachments/a">`,
		`<img src="x.png">`,
		`<img src="//evil.example/x.png">`,
		`<img src="https://mail.yildizskylab.com/x.png">`,
		`<img src="https://e.yildizskylab.com/x.png">`,
		`<img src="https://user:pass@evil.example/x.png">`,
	} {
		got := lacks(t, source, "href=\"/", "href=\"trash", "src=\"/", "mail.yildizskylab", "yildizskylab.com/x", "x.png", "user:pass", "evil.example")
		if strings.Contains(got, "href=") || strings.Contains(got, mailhtml.RemoteImageAttribute) {
			t.Errorf("%q kept an address: %s", source, got)
		}
	}
	// A link elsewhere, and mail, stay; they open in a new tab with nothing
	// of this page.
	got := sanitize(`<a href="https://www.yildizskylab.com/etkinlik?a=1&amp;b=2" target="_self">site</a> <a href="mailto:yk@yildizskylab.com">yaz</a>`).HTML
	for _, want := range []string{
		`<a href="https://www.yildizskylab.com/etkinlik?a=1&amp;b=2" target="_blank" rel="noopener noreferrer nofollow">site</a>`,
		`<a href="mailto:yk@yildizskylab.com" target="_blank" rel="noopener noreferrer nofollow">yaz</a>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("want %s in\n%s", want, got)
		}
	}
}

// SkyMail's own site and the club's hosts, spelled as a browser or a lookup
// still reads them.
func TestOwnHostsSpelledOtherwiseGo(t *testing.T) {
	for _, host := range []string{
		"mail.yildizskylab.com.",                    // a trailing dot
		"mail\uff0eyildizskylab\uff0ecom",           // full-width dots
		"\uff4d\uff41\uff49\uff4c.yildizskylab.com", // full-width letters
		"ma\u00adil.yildizskylab.com",               // a soft hyphen
		"MAIL.YILDIZSKYLAB.COM",
	} {
		got := sanitize(`<a href="https://` + host + `/v1/me">a</a><img src="https://` + host + `/p.png">`)
		if strings.Contains(got.HTML, "href=") || strings.Contains(got.HTML, mailhtml.RemoteImageAttribute) || len(got.RemoteImages) != 0 {
			t.Errorf("%q kept: %s %q", host, got.HTML, got.RemoteImages)
		}
	}
	for _, host := range []string{"e.yildizskylab.com.", "e\uff0eyildizskylab.com", "\uff45.yildizskylab.com", "e.yildiz\u00adskylab.com"} {
		if got := sanitize(`<img src="https://` + host + `/p.png">`); len(got.RemoteImages) != 0 || got.HTML != "<img/>" {
			t.Errorf("club image %q kept: %s", host, got.HTML)
		}
	}
	// A name DNS cannot read is no link; an international one is followed
	// in its ASCII form.
	if got := sanitize(`<a href="https://a%20b.example/">a</a>`).HTML; strings.Contains(got, "href=") {
		t.Errorf("an unreadable host kept: %s", got)
	}
	if got := sanitize("<a href=\"https://B\u00fccher.example/x\">a</a><img src=\"https://B\u00fccher.example/p.png\">"); !strings.Contains(got.HTML, `href="https://xn--bcher-kva.example/x"`) ||
		len(got.RemoteImages) != 1 || got.RemoteImages[0] != "https://xn--bcher-kva.example/p.png" {
		t.Errorf("international host: %s %q", got.HTML, got.RemoteImages)
	}
}

func TestSrcsetBackgroundAndURLsInStylesGo(t *testing.T) {
	for _, source := range []string{
		// Every candidate of a srcset: the attribute never stays.
		`<img src="cid:logo@x" srcset="cid:logo@x 1x, /v1/me/messages/1/attachments/b 2x">`,
		`<img srcset="https://evil.example/a.png 1x, https://evil.example/b.png 2x">`,
		`<picture><source srcset="https://evil.example/a.png"><img src="cid:logo@x"></picture>`,
		`<table background="https://evil.example/bg.png"><tr><td background="/x.png">a</td></tr></table>`,
		`<body background="https://evil.example/bg.png">a</body>`,
		`<div style="background: url(https://evil.example/a.png)">a</div>`,
		`<div style="background-image: url('/v1/me/x')">a</div>`,
		// Encoded url(): an entity the parser decodes, a CSS escape.
		`<div style="color: red; background-color: &#117;rl(https://evil.example/a.png)">a</div>`,
		`<div style="color: u\72 l(https://evil.example/a.png)">a</div>`,
		`<div style="color: \75 rl(https://evil.example/a.png)">a</div>`,
		`<div style="width: calc(1px + url(https://evil.example/a.png))">a</div>`,
		`<div style="color: red; color: image-set('https://evil.example/a.png' 1x)">a</div>`,
		`<div style="list-style-image: url(https://evil.example/a.png); content: url(x); cursor: url(x), auto">a</div>`,
		`<div style="font-family: a/**/rl(https://evil.example/a.png)">a</div>`,
		`<video poster="https://evil.example/p.png"></video><input type="image" src="https://evil.example/i.png">`,
	} {
		lacks(t, source, "srcset", "background=", "url(", "evil.example", "image-set", "/v1/me/x", "/x.png", "poster", "\\")
	}
	got := sanitize(`<div style="color: #333; background-color: rgb(1, 2, 3); font-family: 'Segoe UI', Arial; position: fixed; z-index: 9">a</div>`).HTML
	if !strings.Contains(got, `style="color: #333; background-color: rgb(1, 2, 3); font-family: &#39;Segoe UI&#39;, Arial"`) {
		t.Errorf("plain styles: %s", got)
	}
}

func TestImages(t *testing.T) {
	r := sanitize(`<p><img src="cid:logo@x" alt="Logo & Co" width="120"><img src="CID:%3Clogo@x%3E"><img src="cid:other@x">` +
		`<img src="https://tracker.example/p.gif?u=1" alt="t"><img src=" http://cdn.example/a.png "></p>`)
	for _, want := range []string{
		`<img src="/v1/me/messages/7/attachments/att-1?inline=1" alt="Logo &amp; Co" width="120"/>`,
		`<img src="/v1/me/messages/7/attachments/att-1?inline=1"/>`,
		`<img/>`,
		`<img ` + mailhtml.RemoteImageAttribute + `="/v1/me/messages/7/remote-images/0" alt="t"/>`,
		`<img ` + mailhtml.RemoteImageAttribute + `="/v1/me/messages/7/remote-images/1"/>`,
	} {
		if !strings.Contains(r.HTML, want) {
			t.Errorf("want %s in\n%s", want, r.HTML)
		}
	}
	if strings.Contains(r.HTML, "tracker.example") || strings.Contains(r.HTML, "cdn.example") {
		t.Errorf("a remote address reached the page: %s", r.HTML)
	}
	if len(r.RemoteImages) != 2 || r.RemoteImages[0] != "https://tracker.example/p.gif?u=1" || r.RemoteImages[1] != "http://cdn.example/a.png" {
		t.Errorf("remote images %q", r.RemoteImages)
	}
	if got := mailhtml.RemoteImages(`<img src="https://tracker.example/p.gif?u=1"><img src="cid:logo@x"><img src="http://cdn.example/a.png">`); len(got) != 2 || got[1] != "http://cdn.example/a.png" {
		t.Errorf("RemoteImages %q", got)
	}
}

func TestTextAndLayoutStay(t *testing.T) {
	source := `<html><head><title>t</title><style>p{}</style></head><body bgcolor="#fff">` +
		`<table width="100%" cellpadding="0"><tr><td align="center" valign="top" style="padding: 8px">Merhaba &lt;b&gt; <b>Ayşe</b>,</td></tr></table>` +
		`<blockquote>alıntı</blockquote><custom-tag>iç metin</custom-tag><!-- yorum --><p class="x" id="y">son</p></body></html>`
	got := sanitize(source).HTML
	want := `<table width="100%" cellpadding="0"><tbody><tr><td align="center" valign="top" style="padding: 8px">Merhaba &lt;b&gt; <b>Ayşe</b>,</td></tr></tbody></table>` +
		`<blockquote>alıntı</blockquote>iç metin<p>son</p>`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestAnOutgoingBodyKeepsItsRemoteImages(t *testing.T) {
	out := mailhtml.Options{Outgoing: true}
	got := mailhtml.Sanitize(`<p onclick="alert(1)">Merhaba</p><script>alert(1)</script>`+
		`<img src="https://cdn.example.com/logo.png" alt="logo"><img src="http://example.org/a.gif">`+
		`<img src="https://yildizskylab.com/logo.png"><img src="https://mail.yildizskylab.com/x.png">`+
		`<img src="cid:logo@x"><img src="data:image/png;base64,AAAA"><img src="/v1/me/x"><img src="javascript:alert(1)">`+
		`<a href="https://example.com/a">a</a><a href="javascript:alert(1)">b</a>`, out)
	for _, want := range []string{`src="https://cdn.example.com/logo.png"`, `src="http://example.org/a.gif"`,
		`src="https://yildizskylab.com/logo.png"`, `href="https://example.com/a"`, "Merhaba"} {
		if !strings.Contains(got.HTML, want) {
			t.Errorf("lost %s:\n%s", want, got.HTML)
		}
	}
	for _, bad := range []string{"<script", "onclick", "alert(", "mail.yildizskylab.com", "cid:", "data:", "/v1/me/x", mailhtml.RemoteImageAttribute} {
		if strings.Contains(got.HTML, bad) {
			t.Errorf("kept %s:\n%s", bad, got.HTML)
		}
	}
	if len(got.RemoteImages) != 0 {
		t.Errorf("an outgoing body has no proxied images: %v", got.RemoteImages)
	}
}

func TestASignatureIsLimitedHTML(t *testing.T) {
	got := mailhtml.Sanitize(`<p style="color:red" class="x"><b>Kağan</b> <i>Kıvanç</i> <u>YK</u><br>`+
		`<a href="https://yildizskylab.com" onclick="x()">site</a> <a href="javascript:alert(1)">kötü</a>`+
		`<img src="https://example.com/logo.png"><table><tr><td>tablo</td></tr></table><h1>başlık</h1>`+
		`<script>alert(1)</script><span title="t">s</span></p>`, mailhtml.Options{Outgoing: true, Signature: true}).HTML
	want := `<p><b>Kağan</b> <i>Kıvanç</i> <u>YK</u><br/>` +
		`<a href="https://yildizskylab.com" target="_blank" rel="noopener noreferrer nofollow">site</a> <a target="_blank" rel="noopener noreferrer nofollow">kötü</a>` +
		// The parser closes the paragraph before the table, as a browser.
		`</p>tablobaşlık<span>s</span><p></p>`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}
