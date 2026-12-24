package claudepool

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func zipped(t *testing.T, body string) []byte {
	t.Helper()
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	_, err := z.Write([]byte(body))
	must(t, err)
	must(t, z.Close())
	return out.Bytes()
}

// The setting is read for each request. Only large bodies are compressed,
// only for Anthropic, and what arrives is the same prompt either way.
func TestRequestCompression(t *testing.T) {
	f := active(t)
	writeClaudeProfile(t, f.Store, "blue", "uuid-p0", "")
	type arrival struct{ encoding, body string }
	var arrived []arrival
	refuse := 0
	g := f.gateway(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		a := arrival{r.Header.Get("Content-Encoding"), string(raw)}
		if a.encoding == "gzip" {
			z, err := gzip.NewReader(bytes.NewReader(raw))
			must(t, err)
			plain, err := io.ReadAll(z)
			must(t, err)
			a.body = string(plain)
		}
		arrived = append(arrived, a)
		if refuse == 1 && a.encoding != "" || refuse == 2 {
			http.Error(w, "no", 400)
			return
		}
		io.WriteString(w, "{}")
	})
	g.compressTo = g.upstream
	s := httptest.NewServer(g)
	defer s.Close()
	prompt := func(size int) string {
		return `{"model":"claude-opus-5","messages":[{"role":"user","content":"` + strings.Repeat("water and stone ", size/16) + `"}],"metadata":{"user_id":"{\"account_uuid\":\"client\",\"session_id\":\"same-session\"}"}}`
	}
	small, large := prompt(1000), prompt(200000)
	send := func(body []byte, encoding string, status int, want ...string) {
		t.Helper()
		arrived = nil
		req, err := http.NewRequestWithContext(t.Context(), "POST", s.URL+"/v1/messages", bytes.NewReader(body))
		must(t, err)
		req.Header.Set("Authorization", "Bearer local-test")
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		resp.Body.Close()
		if resp.StatusCode != status || len(arrived) != len(want) {
			t.Fatalf("status %d with %d requests, want %d with %d", resp.StatusCode, len(arrived), status, len(want))
		}
		for i, a := range arrived {
			if a.encoding != want[i] || !strings.Contains(a.body, "water and stone") || !strings.Contains(a.body, "uuid-p0") {
				t.Fatalf("request %d arrived with encoding %q, want %q", i, a.encoding, want[i])
			}
		}
	}
	// Off, as it ships; a client's own gzip is unpacked, not refused.
	send([]byte(large), "", 200, "")
	send(zipped(t, large), "gzip", 200, "")
	send([]byte(large), "gzip", 400)
	send([]byte(large), "br", 415)

	must(t, f.SetCompress(true))
	send([]byte(large), "", 200, "gzip")
	send(zipped(t, large), "gzip", 200, "gzip")
	send([]byte(small), "", 200, "")
	g.compressTo = anthropic
	send([]byte(large), "", 200, "")
	g.compressTo = g.upstream
	must(t, f.SetCompress(false))
	send([]byte(large), "", 200, "")
	must(t, f.SetCompress(true))

	// A request that is invalid either way says nothing about the encoding.
	refuse = 2
	send([]byte(large), "", 400, "gzip", "")
	refuse = 1
	send([]byte(large), "", 200, "gzip", "")
	send([]byte(large), "", 200, "")
	if !g.counts().CompressRefused || !f.view(t).Compress {
		t.Fatal("the refusal is not reported")
	}
}

func TestUnpackIsBounded(t *testing.T) {
	if _, status := unpack(zipped(t, strings.Repeat("a", 5000)), []string{"gzip"}, 4999); status != 413 {
		t.Fatalf("status %d", status)
	}
}
