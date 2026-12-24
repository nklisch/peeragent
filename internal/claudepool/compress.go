package claudepool

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
)

const anthropic = "https://api.anthropic.com"

// compressMin is the smallest body worth compressing: a conversation is
// hundreds of kilobytes and is sent whole with every turn.
const compressMin = 32 << 10

// SetCompress lets the gateway gzip large requests to Anthropic, as Claude
// Code itself does on a direct connection. The gateway reads the setting for
// each request, so a change needs no restart.
func (s Store) SetCompress(on bool) error {
	return s.Update(time.Now().UTC(), func(cfg *accountpool.Config, _ *accountpool.State) ([]accountpool.Event, error) {
		cfg.ClaudeCompress = on
		return nil, nil
	})
}

// pack is the body compressed for Anthropic, nil when it goes as it is. The
// fastest level gives most of the saving at a third of the usual level's cost.
func (g *gateway) pack(body []byte, on bool) []byte {
	if !on || len(body) < compressMin || g.upstream != g.compressTo || g.compressRefused.Load() {
		return nil
	}
	var out bytes.Buffer
	out.Grow(len(body) / 2)
	z, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		return nil
	}
	if _, err := z.Write(body); err != nil || z.Close() != nil || out.Len() >= len(body) {
		return nil
	}
	return out.Bytes()
}

// unpack undoes a client's own compression, since routing reads the body. What
// it returns is sent on like any other body, so nothing is compressed twice.
// A nonzero status refuses the request.
func unpack(raw []byte, encodings []string, limit int64) ([]byte, int) {
	switch strings.ToLower(strings.TrimSpace(strings.Join(encodings, ","))) {
	case "", "identity":
		return raw, 0
	case "gzip", "x-gzip":
	default:
		return nil, http.StatusUnsupportedMediaType
	}
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, http.StatusBadRequest
	}
	out, err := io.ReadAll(http.MaxBytesReader(nil, z, limit))
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		return nil, http.StatusRequestEntityTooLarge
	case err != nil:
		return nil, http.StatusBadRequest
	}
	return out, 0
}
