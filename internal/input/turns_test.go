package input

import (
	"strings"
	"testing"
)

func TestTurnCommandsParseTheirOneShape(t *testing.T) {
	getwd := func() (string, error) { return "/work", nil }
	park, err := Parse([]string{"park", "197233", "--optional", "/s/x.exit", "heavy:124bcd616fc04d5ab21a11891f75cc55", "--first", "--text"}, nil, getwd)
	if err != nil || park.Turn == nil || park.Turn.Command != "park" || !park.Turn.First || park.Turn.All || park.JSON ||
		strings.Join(park.Turn.Handles, ",") != "197233,heavy:124bcd616fc04d5ab21a11891f75cc55" || strings.Join(park.Turn.Optional, ",") != "/s/x.exit" {
		t.Fatalf("park %#v %v", park.Turn, err)
	}
	parkAll, err := Parse([]string{"park", "--all", "197233", "197234"}, nil, getwd)
	if err != nil || parkAll.Turn == nil || !parkAll.Turn.All || parkAll.Turn.First || strings.Join(parkAll.Turn.Handles, ",") != "197233,197234" {
		t.Fatalf("park --all %#v %v", parkAll.Turn, err)
	}
	if _, err := Parse([]string{"park", "--first", "--all", "197233"}, nil, getwd); err == nil {
		t.Fatal("park accepted both --first and --all")
	}
	if _, err := Parse([]string{"list", "--all"}, nil, getwd); err == nil {
		t.Fatal("list accepted --all")
	}
	list, err := Parse([]string{"list", "--session", "abc"}, nil, getwd)
	if err != nil || list.Turn.Session != "abc" || !list.JSON {
		t.Fatalf("list %#v %v", list.Turn, err)
	}
	if _, err := Parse([]string{"list", "--session", "abc", "--parked"}, nil, getwd); err == nil {
		t.Fatal("list took two scopes")
	}
	if _, err := Parse([]string{"list"}, nil, getwd); err == nil || !strings.Contains(err.Error(), "--jobs --all") {
		t.Fatalf("an unscoped list: %v", err)
	}
	wait, err := Parse([]string{"wait", "20261217T080729Z-37f3d9d0", "--cwd", "/w", "--fresh-in", "/r"}, nil, getwd)
	if err != nil || wait.Turn.JobID != "20261217T080729Z-37f3d9d0" || wait.Turn.CWD != "/w" || wait.Turn.FreshIn != "/r" {
		t.Fatalf("wait %#v %v", wait.Turn, err)
	}
	if _, err := Parse([]string{"wait", "not-a-job"}, nil, getwd); err == nil {
		t.Fatal("wait took a malformed job id")
	}
	if _, err := Parse([]string{"finish"}, nil, getwd); err == nil {
		t.Fatal("finish took no report")
	}
	launch, err := Parse([]string{"--agent", "codex", "--model", "luna", "--async", "--key", "judge:ev-1", "--returns", "handoff", "--", "work"}, nil, getwd)
	if err != nil || launch.Key != "judge:ev-1" || launch.Returns != "handoff" {
		t.Fatalf("launch %#v %v", launch, err)
	}
	if _, err := Parse([]string{"--agent", "codex", "--model", "luna", "--returns", "Hand Off", "--", "work"}, nil, getwd); err == nil {
		t.Fatal("a return kind of two words was taken")
	}
}
