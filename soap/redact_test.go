package soap

import (
	"strings"
	"testing"
	"time"
)

func TestSnippet_HidesCredentialsInEveryForm(t *testing.T) {
	const secret = "SECRETO"
	for name, body := range map[string]string{
		"cdata":               "<token><![CDATA[" + secret + "]]></token>",
		"line-wrapped":        "&lt;token&gt;AAA&#13;\n" + secret + "&lt;/token&gt;",
		"escaped attribute":   "&lt;token a=&quot;1&quot;&gt;" + secret + "&lt;/token&gt;",
		"numeric entities":    "&#60;token&#62;" + secret + "&#60;/token&#62;",
		"hex entities":        "&#x3C;ar:sign&#x3E;" + secret + "&#x3C;/ar:sign&#x3E;",
		"escaped twice":       "&amp;lt;token&amp;gt;" + secret + "&amp;lt;/token&amp;gt;",
		"cut before the end":  "<ar:in0 x='1'>" + secret,
		"nested in other tag": "<a><Token>" + secret + "</Token><sign>" + secret + "</sign></a>",
	} {
		if got := snippet([]byte(body), 500); strings.Contains(got, secret) {
			t.Errorf("%s: leaked in %q", name, got)
		}
		if got := (&Fault{Code: "x", String: body}).Error(); strings.Contains(got, secret) {
			t.Errorf("%s: leaked in the fault %q", name, got)
		}
	}
}

func TestSnippet_KeepsTheRest(t *testing.T) {
	got := snippet([]byte("<html>502 Bad Gateway <token>x</token> nginx</html>"), 500)
	if !strings.Contains(got, "502 Bad Gateway") || !strings.Contains(got, "nginx") {
		t.Errorf("lost the diagnostic: %q", got)
	}
}

// Only a few hundred bytes are kept, so a huge body must not cost seconds.
func TestSnippet_HugeBodyIsCheap(t *testing.T) {
	body := []byte(strings.Repeat("<token>", 10<<20/7))
	start := time.Now()
	_ = snippet(body, 500)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("took %v", d)
	}
}
