package agypool

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
)

// An older peeragent still running a job rewrites state.json without the
// quota fields it does not know; the readings survive in pool.sqlite.
func TestReadingsSurviveAnOlderPeeragentRewritingState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dropQuota bool
		kept      bool
	}{
		{"state.json rewritten without quota", false, true},
		{"control: pool.sqlite gone too", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := poolWith(t)
			now := time.Now().UTC()
			if err := store.keepReadings("a", reading(0.4, now.Add(time.Hour), now), QuotaFromJob, now); err != nil {
				t.Fatal(err)
			}
			// What an older binary writes: the state it knows, nothing else.
			type olderGroup struct {
				HeldUntil time.Time `json:"held_until,omitzero"`
				Resets    []Reset   `json:"resets,omitempty"`
			}
			type olderAccount struct {
				LastUsedAt time.Time             `json:"last_used_at,omitzero"`
				Groups     map[string]olderGroup `json:"groups,omitempty"`
			}
			var older struct {
				Accounts map[string]olderAccount `json:"accounts,omitempty"`
			}
			data, _ := os.ReadFile(filepath.Join(store.Root, "state.json"))
			if err := json.Unmarshal(data, &older); err != nil {
				t.Fatal(err)
			}
			if err := writeJSON(filepath.Join(store.Root, "state.json"), older); err != nil {
				t.Fatal(err)
			}
			if tc.dropQuota {
				_ = os.Remove(filepath.Join(store.Root, "pool.sqlite"))
			}
			_, st, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			q := st.Accounts["a"].Groups[gemini.QuotaGroupGemini].Quota
			if (q != nil && len(q.Windows) == 1 && q.Windows[0].Fraction == 0.4) != tc.kept {
				t.Fatalf("reading %+v, kept %v", q, tc.kept)
			}
		})
	}
}
