package workbenchfmt

import (
	"strings"
	"testing"
)

func TestModelPathAliases(t *testing.T) {
	seen := map[string]bool{}
	for _, path := range []string{"/private/a.gguf", `C:\models\b.gguf`, `\\server\share\c.gguf`, "file:///private/d.gguf"} {
		alias := Model(path)
		if !strings.HasPrefix(alias, "local-file-") || seen[alias] || Selector("provider/"+path) != "provider/"+alias {
			t.Errorf("inconsistent alias for %q: %q", path, alias)
		}
		seen[alias] = true
	}
	for _, id := range []string{"model:8b", "org/model", "provider/org/model"} {
		if Selector(id) != id {
			t.Errorf("changed ordinary selector %q", id)
		}
	}
}

func TestMarkdownPreservesLabels(t *testing.T) {
	if got := Code("a  b\r\nc"); got != "`a  b c`" {
		t.Errorf("multiline code = %q", got)
	}
	if got := Code("`a``b"); got != "``` `a``b ```" {
		t.Errorf("backtick delimiter = %q", got)
	}
	if got := Cell("a|b"); got != `a\|b` {
		t.Errorf("table cell = %q", got)
	}
}
