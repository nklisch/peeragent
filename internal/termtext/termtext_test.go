package termtext

import (
	"bytes"
	"testing"
)

func TestStripRemovesEscapesAndControls(t *testing.T) {
	cases := map[string]string{
		"   \x1b[94mhttps://auth.openai.com/codex/device\x1b[0m": "   https://auth.openai.com/codex/device",
		"\x1b[1;38;5;208mbold\x1b[m plain":                       "bold plain",
		"\x1b]0;title\x07after":                                  "after",
		"\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\":    "link",
		"a\r\nb\rc":             "a\nb\nc",
		"tab\tkept\x00\x08gone": "tab\tkeptgone",
		"\x1b(Bcharset":         "charset",
		"plain ü text":          "plain ü text",
	}
	for in, want := range cases {
		if got := Strip(in); got != want {
			t.Errorf("Strip(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWriterStripsSequencesSplitAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out)
	for _, part := range []string{"   \x1b[9", "4mXXXX-", "YYYYY\x1b", "[0m\r", "\nnext\n"} {
		if n, err := w.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatalf("Write(%q) = %d, %v", part, n, err)
		}
	}
	if got, want := out.String(), "   XXXX-YYYYY\nnext\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
