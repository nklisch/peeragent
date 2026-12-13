package poolpage

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"

	"path/filepath"
	"regexp"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
)

type Center struct {
	Tokens    string `json:"tokens"`
	css       []byte
	Origin    string `json:"origin"`
	ModelPick string `json:"model_pick"`
}

// The optional integration must never prevent access to the standalone accounts page.
func LoadCenter() Center {
	dir, err := os.UserConfigDir()
	if err != nil {
		return Center{}
	}
	data, err := os.ReadFile(filepath.Join(dir, "peeragent", "command-center.json"))
	if errors.Is(err, os.ErrNotExist) {
		return Center{}
	}
	var center Center
	if err != nil || json.Unmarshal(data, &center) != nil ||
		(center.ModelPick != "" && !filepath.IsAbs(center.ModelPick)) ||
		(center.Origin != "" && !originPattern.MatchString(center.Origin)) {
		log.Print("Invalid peeragent command-center.json: expected an HTTP(S) origin and optional absolute model_pick path")
		return Center{}
	}
	if center.Tokens != "" && filepath.IsAbs(center.Tokens) && filepath.Ext(center.Tokens) == ".css" {
		center.css, err = os.ReadFile(center.Tokens)
		if err != nil {
			log.Print("Cannot load command center tokens, using local colors")
		}
	}
	return center
}

// Accept a single CSP host source, never wildcards, paths or additional directives.
var originPattern = regexp.MustCompile(`^https?://[a-zA-Z0-9.-]+(:[0-9]{1,5})?$`)
var framePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func (s *Server) frameOrigin(r *http.Request) string {
	origin := s.opts.Center.Origin
	if origin != "" && r.URL.Path == "/" && r.URL.Query().Get("cc_origin") == origin &&
		framePattern.MatchString(r.URL.Query().Get("cc_frame")) {
		return origin
	}
	return ""
}

// Bound memory if a misconfigured launcher prints a log instead of a daily record.
type recordOutput []byte

func (out *recordOutput) Write(p []byte) (int, error) {
	if len(*out)+len(p) > 4<<20 {
		return 0, errors.New("model-pick record exceeds 4 MiB")
	}
	*out = append(*out, p...)
	return len(p), nil
}

func (s *Server) assignments(w http.ResponseWriter, r *http.Request) {
	if !s.fromPage(r) {
		http.Error(w, "Open the accounts page", http.StatusForbidden)
		return
	}
	// Only the installed tool selects fields from its log. No request data reaches the command.
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var data recordOutput
	cmd, err := executil.CommandContext(ctx, s.opts.Center.ModelPick, []string{"record"})
	if err == nil {
		// A launcher can leave stdout open in a descendant after exiting.
		cmd.WaitDelay = 2 * time.Second
		cmd.Stdout = &data
		err = cmd.Run()
	}
	if err != nil || !json.Valid(data) {
		http.Error(w, "Cannot read model-pick record", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (s *Server) fromPage(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(s.csrf)) == 1 && (origin == "" || origin == "http://"+r.Host)
}
