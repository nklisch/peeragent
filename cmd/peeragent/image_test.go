package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
	"github.com/nklisch/peeragent/internal/testsupport/fakeagy"
)

func TestImageJobs(t *testing.T) {
	for _, agent := range []string{"codex", "gemini"} {
		t.Run(agent, func(t *testing.T) {
			const report = `{"image":"result","prompt":"a moon","tries":2,"refusals":[],"observations":["one moon"],"passed":true}`
			cwd, _ := fakeAgyEnvironment(t, fakeagy.Script{Updates: []map[string]any{fakeagy.Text(report)}})
			t.Setenv("HOME", cwd)
			t.Setenv("USERPROFILE", cwd)
			t.Setenv("CODEX_HOME", cwd)
			t.Setenv("PEERAGENT_CODEX_POOL_DIR", filepath.Join(cwd, "codex-pool"))
			t.Setenv("PEERAGENT_FAKE_MODE", "image")
			encoded, _ := json.Marshal(report)
			t.Setenv("PEERAGENT_IMAGE_REPORT", string(encoded))
			dir := filepath.Join(cwd, "generated_images", "fake-session")
			var buf bytes.Buffer
			im := image.NewRGBA(image.Rect(0, 0, 4, 2))
			if agent == "gemini" {
				dir = filepath.Join(cwd, ".gemini", "antigravity-cli", "brain", "acp-session-1")
				if err := jpeg.Encode(&buf, im, nil); err != nil {
					t.Fatal(err)
				}
			} else if err := png.Encode(&buf, im); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "result"), buf.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"image", "--agent", agent, "--out", "moon.png", "--shape", "wide", "--check", "one moon"}
			if agent == "gemini" {
				args = append(args, "--async")
			}
			res := cliResult(t, cwd, append(args, "moonlight")...)
			if agent == "gemini" {
				res = cliResult(t, cwd, "--wait", res.Metadata.JobID)
			}
			out := filepath.Join(cwd, "moon.png")
			data, err := os.ReadFile(out + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var record imageRecord
			if err = json.Unmarshal(data, &record); err != nil || record.Provider != agent || record.Prompt != "a moon" || record.Tries != 2 || record.Job != res.Metadata.JobID || record.Width != 4 {
				t.Fatalf("%v %s", err, data)
			}
			data, err = os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = png.Decode(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			if agent == "gemini" {
				data, err = os.ReadFile(record.Original)
				if err != nil || !bytes.Equal(data, buf.Bytes()) {
					t.Fatalf("lost JPEG: %v", err)
				}
			}
		})
	}
}
func TestImageCapability(t *testing.T) {
	_, err := parseCommand([]string{"image", "--agent", "gemini", "--transparent", "--out", "x.png", "icon"})
	if err == nil || !strings.Contains(err.Error(), "--agent codex") {
		t.Fatal(err)
	}
}

func TestImageRejectsIncompleteOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "generated_images", "thread")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "result.png"), buf.Bytes()[:buf.Len()-10], 0600); err != nil {
		t.Fatal(err)
	}
	spec := &jobs.ImageSpec{Out: filepath.Join(home, "output.png")}
	rec := imageRecord{ImageSpec: spec, Provider: "codex", Format: "png"}
	err := rec.collect(jobs.Job{}, result.Metadata{Agent: "codex", AgentSession: "thread"}, `{"image":"result.png","tries":1,"prompt":"a moon","passed":true}`)
	if err == nil || !strings.Contains(err.Error(), "decode generated image") {
		t.Fatalf("truncated PNG: %v", err)
	}
	if _, err = os.Stat(spec.Out); !os.IsNotExist(err) {
		t.Fatalf("unexpected output: %v", err)
	}
}

func TestImageSourceAndBrief(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "first.png")
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "brief")
	if err := os.WriteFile(file, []byte("Paint the moon"), 0600); err != nil {
		t.Fatal(err)
	}
	req, err := parseCommand([]string{"image", "--transparent", "--ref", path, "--check", "stars", "--check", "blue", "--out", "moon.png", "--prompt-file", file})
	if err != nil {
		t.Fatal(err)
	}
	if req.Agent != "codex" || !strings.Contains(req.TaskText, "Paint the moon") || len(req.Image.Checks) != 2 || req.Image.Sources[0] != path {
		t.Fatal(req)
	}
}

func TestImageToolRecord(t *testing.T) {
	const log = `{"payload":{"type":"item_completed","item":{"kind":"image_gen.generation","status":"failed","failure":{"code":"rejected"}}}}
{"payload":{"type":"item_completed","item":{"kind":"image_gen.generation","status":"completed","savedPath":"moon.png","revisedPrompt":"actual prompt"}}}
{"payload":{"type":"item_completed","item":{"kind":"image_gen.generation","status":"completed","savedPath":"other.png","revisedPrompt":"other prompt"}}}`
	var r imageRecord
	r.Image = "moon.png"
	r.readGenerations(bufio.NewReader(strings.NewReader(log)))
	if r.Prompt != "actual prompt" || r.Tries != 3 || len(r.Refusals) != 1 || !strings.Contains(r.Refusals[0], "rejected") {
		t.Fatalf("%+v", r)
	}
}
