package content

import (
	"strings"
	"testing"
)

func TestLinkifyLegalCitations(t *testing.T) {
	in := `<p>Según el art. 1124 CC y el artículo 138 del CP.</p><pre><code>art. 1124 CC</code></pre>`
	out := LinkifyLegalCitations(in, "https://bcloud.es.eu.org")
	if !strings.Contains(out, `href="https://bcloud.es.eu.org/l/BOE-A-1889-4763#art=art-1124"`) {
		t.Fatalf("expected CC citation link, got: %s", out)
	}
	if !strings.Contains(out, `href="https://bcloud.es.eu.org/l/BOE-A-1995-25444#art=art-138"`) {
		t.Fatalf("expected CP citation link, got: %s", out)
	}
	if strings.Count(out, "BOE-A-1889-4763") != 1 {
		t.Fatalf("expected code block not to be linkified, got: %s", out)
	}
}
