package signature

import (
	"strings"
	"testing"
)

func TestClean(t *testing.T) {
	got, err := Clean(`<div style="color:red"><b>Kağan</b> <i>Kıvanç</i><br><a href="https://yildizskylab.com">site</a><img src="https://example.com/x.png"><script>x()</script></div>`)
	want := `<div><b>Kağan</b> <i>Kıvanç</i><br/><a href="https://yildizskylab.com" target="_blank" rel="noopener noreferrer nofollow">site</a></div>`
	if err != nil || got != want {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := Clean(strings.Repeat("ş", MaxLength+1)); err != ErrTooLong {
		t.Errorf("too long: %v", err)
	}
	if got, err := Clean(strings.Repeat("ş", MaxLength)); err != nil || got == "" {
		t.Errorf("the most: %v", err)
	}
	if _, err := Clean(strings.Repeat("<b></b>", maxSource)); err != ErrTooLong {
		t.Errorf("a long source: %v", err)
	}
	if got, _ := Clean(""); got != "" {
		t.Errorf("none: %q", got)
	}
}
