package agypool

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/testsupport/agystore"
)

func TestSpendIsReadFromTheAccountsOwnStoresPerQuotaGroup(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	dir := t.TempDir()
	conversations := ConversationsDir(dir)
	neon := agystore.Usage{ModelID: 1532, Input: 1000, Cached: 9000, Output: 500, ID: "gen-1"}
	if err := agystore.Write(filepath.Join(conversations, "a.db"),
		[]agystore.Generation{
			{Idx: 0, ModelID: 1532, Model: "Gemini 4 Neon", At: now.Add(-time.Hour), Usage: neon},
			// Opus named only by its id; a retry counts too.
			{Idx: 1, ModelID: 1402, At: now.Add(-30 * time.Minute), Usage: agystore.Usage{ModelID: 1402, Input: 200, Output: 100, ID: "gen-2"},
				Retries: []agystore.Usage{{ModelID: 1402, Input: 50, Output: 5, ID: "gen-2-retry"}}},
			// Before the Gemini group's reset.
			{Idx: 2, ModelID: 1532, Model: "Gemini 4 Neon", At: now.Add(-5 * time.Hour), Usage: agystore.Usage{ModelID: 1532, Input: 7000, ID: "gen-0"}},
		},
		// The step's copy of gen-1 is the same generation.
		[]agystore.Step{{Idx: 0, ModelID: 1532, Model: "Gemini 4 Neon", At: now.Add(-time.Hour), Usage: neon}},
	); err != nil {
		t.Fatal(err)
	}
	if err := agystore.WriteIndex(filepath.Join(conversations, "conversation_summaries.db")); err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(dir, gemini.AppDataDir, "antigravity-oauth-token")
	if err := os.WriteFile(credential, []byte("never read"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(conversations, "a.db"))

	reader := NewSpendReader()
	records, err := reader.Read(dir, time.Time{})
	if err != nil || len(records) != 4 {
		t.Fatalf("records %+v %v", records, err)
	}
	reset := now.Add(-2 * time.Hour)
	st := AccountState{Groups: map[string]GroupState{gemini.QuotaGroupGemini: {Resets: []Reset{
		{At: now.Add(-7 * time.Hour), Told: now.Add(-9 * time.Hour)},
		{At: reset, Told: now.Add(-4 * time.Hour)},
	}}}}
	spend := AccountSpend(records, st, now)
	g, o := spend[0], spend[1]
	if !g.SinceReset || !g.Since.Equal(reset) || g.Input != 1000 || g.Cached != 9000 || g.Output != 500 {
		t.Fatalf("gemini %+v", g)
	}
	// It ran out at the stop told 4 hours ago, in the window from the reset
	// 7 hours ago: the 7000 tokens 5 hours ago.
	if g.LastRanOut != 7000 || !g.LastRanOutAt.Equal(now.Add(-4*time.Hour)) {
		t.Fatalf("estimate %+v", g)
	}
	// No reset known for Opus: the last day, said so.
	if o.SinceReset || o.Input != 250 || o.Output != 105 || o.LastRanOut != 0 {
		t.Fatalf("opus %+v", o)
	}
	if after, _ := os.ReadFile(filepath.Join(conversations, "a.db")); !bytes.Equal(before, after) {
		t.Fatal("reading changed the store")
	}

	// An unchanged store is not decoded again: the same bytes with the same
	// size and time still read as before, even when garbled.
	path := filepath.Join(conversations, "a.db")
	info, _ := os.Stat(path)
	if err := os.WriteFile(path, bytes.Repeat([]byte{0}, int(info.Size())), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, info.ModTime(), info.ModTime())
	if again, err := reader.Read(dir, time.Time{}); err != nil || len(again) != 4 {
		t.Fatalf("cached read %d %v", len(again), err)
	}
	// Control: once its time changes it is read again, and a store that
	// cannot be read is named while the rest still count.
	_ = os.Chtimes(path, now, now)
	if _, err := reader.Read(dir, time.Time{}); err == nil {
		t.Fatal("a garbled store read without complaint")
	}
	// A folder with no conversations has no spend and no error.
	if none, err := reader.Read(t.TempDir(), time.Time{}); err != nil || len(none) != 0 {
		t.Fatalf("empty folder %v %v", none, err)
	}
}

// A live conversation is read on from where the last look ended: a dozen of
// them, read whole every half minute, kept the drive busy all day.
func TestAStoreThatGrewIsReadOnFromItsLastRows(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	dir := t.TempDir()
	path := filepath.Join(ConversationsDir(dir), "live.db")
	write := func(first int64, count int) {
		var rows []agystore.Generation
		for i := range count {
			usage := agystore.Usage{ModelID: 1532, Input: 1, ID: fmt.Sprintf("gen-%d", i)}
			if i == 0 {
				usage.Input = first
			}
			rows = append(rows, agystore.Generation{Idx: i, ModelID: 1532, Model: "Gemini 4 Neon", At: now, Usage: usage})
		}
		_ = os.Remove(path)
		if err := agystore.Write(path, rows, nil); err != nil {
			t.Fatal(err)
		}
	}
	sum := func(reader *SpendReader, since time.Time) (total int64) {
		records, err := reader.Read(dir, since)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range records {
			total += record.Input
		}
		return total
	}
	reader := NewSpendReader()
	write(100, 20)
	if got := sum(reader, time.Time{}); got != 119 {
		t.Fatalf("first look %d", got)
	}
	// The first row says something else now; only a second reading of it would tell.
	write(500, 23)
	if got := sum(reader, time.Time{}); got != 122 {
		t.Fatalf("grown by three rows %d", got)
	}
	if got := sum(NewSpendReader(), time.Time{}); got != 522 {
		t.Fatalf("control, read whole %d", got)
	}
	if got := sum(reader, now.Add(time.Hour)); got != 0 || len(reader.cache) != 0 {
		t.Fatalf("a store from before the window %d, %d kept", got, len(reader.cache))
	}
}

// A store's address keeps its authority empty for every path form: a drive
// path, a UNC share and a Unix path.
func TestAStoreAddressNamesItsPathWithoutAnAuthority(t *testing.T) {
	const query = "?mode=ro&_pragma=busy_timeout(100)&_pragma=query_only(1)"
	for path, want := range map[string]string{
		"C:/Users/a b/x.db":   "file:///C:/Users/a%20b/x.db",
		"//server/share/x.db": "file:////server/share/x.db",
		"/home/a/x.db":        "file:///home/a/x.db",
	} {
		got := readOnlyStoreURI(path)
		if got != want+query {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
}
