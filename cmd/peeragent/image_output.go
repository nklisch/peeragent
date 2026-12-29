package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/jobs"
	"github.com/nklisch/peeragent/internal/result"
)

type imageReport struct {
	Image        string   `json:"image"`
	Prompt       string   `json:"prompt"`
	Tries        int      `json:"tries"`
	Refusals     []string `json:"refusals"`
	Observations []string `json:"observations"`
	Passed       bool     `json:"passed"`
}

type imageRecord struct {
	*jobs.ImageSpec
	imageReport
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Job          string `json:"job"`
	PromptSource string `json:"prompt_source"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	NativeFormat string `json:"native_format"`
	Format       string `json:"format"`
	Original     string `json:"original,omitempty"`
}

func imageFormat(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "png"
	case ".jpg", ".jpeg":
		return "jpeg"
	}
	return ""
}

func validateSource(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, _, err = image.Decode(f); err != nil {
		return fmt.Errorf("decode %s as PNG or JPEG: %w", path, err)
	}
	return nil
}

func finishImage(job jobs.Job, res *result.Result, message string) {
	if res.FinalMessage != nil {
		message = *res.FinalMessage
	}
	record := imageRecord{ImageSpec: job.Spec.Image, Job: job.ID, Provider: job.Spec.Agent, Model: job.Spec.Model, Format: imageFormat(job.Spec.Image.Out), PromptSource: "agent"}
	if err := record.collect(job, res.Metadata, message); err != nil {
		res.Status = result.StatusFailed
		res.Metadata.ExitCode = 1
		res.Summary = "image: " + err.Error()
		res.FinalMessage = nil
		return
	}
	res.ChangedFiles = []string{record.Out, record.Out + ".json"}
	if record.Original != "" {
		res.ChangedFiles = append(res.ChangedFiles, record.Original)
	}
	res.Summary = fmt.Sprintf("Saved %dx%d %s to %s", record.Width, record.Height, record.Format, record.Out)
}

func (r *imageRecord) collect(job jobs.Job, meta result.Metadata, message string) error {
	start, end := strings.IndexByte(message, '{'), strings.LastIndexByte(message, '}')
	if start < 0 || end <= start {
		return fmt.Errorf("missing tool report: %s", message)
	}
	if err := json.Unmarshal([]byte(message[start:end+1]), &r.imageReport); err != nil {
		return fmt.Errorf("invalid tool report: %w", err)
	}
	if r.Image == "" {
		return fmt.Errorf("no picture returned: %s", message)
	}
	session := meta.AgentSession
	if session == "" || session == "." || !filepath.IsLocal(session) || filepath.Base(session) != session {
		return errors.New("missing or invalid image session")
	}
	dir, err := imageDirectory(meta)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, filepath.Base(r.Image))
	if r.Provider == "codex" {
		r.readCodexLog(job, filepath.Dir(filepath.Dir(dir)), session)
	}
	if r.Tries < 1 || r.Tries > 3 || strings.TrimSpace(r.Prompt) == "" || len(r.Observations) != len(r.Checks) {
		return fmt.Errorf("incomplete or invalid image report: %s", message)
	}
	// Only read a filename inside this account's conversation, even when the
	// reported absolute path or a symlink points elsewhere.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	data, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return fmt.Errorf("read generated image %s: %w", path, err)
	}
	picture, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("decode generated image: %w", err)
	}
	r.Image = path
	r.NativeFormat = format
	r.Width, r.Height = picture.Bounds().Dx(), picture.Bounds().Dy()
	if r.Transparent {
		opaque, ok := picture.(interface{ Opaque() bool })
		if !ok || opaque.Opaque() {
			return errors.New("generated picture has no transparent pixels")
		}
	}
	if r.Shape == "square" && r.Width != r.Height || r.Shape == "wide" && r.Width <= r.Height || r.Shape == "tall" && r.Height <= r.Width {
		return fmt.Errorf("expected %s, got %dx%d", r.Shape, r.Width, r.Height)
	}
	return r.save(picture, data)
}

func (r *imageRecord) save(picture image.Image, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(r.Out), 0755); err != nil {
		return err
	}
	var err error
	if r.NativeFormat != r.Format {
		var buf bytes.Buffer
		if r.Format == "png" {
			err = png.Encode(&buf, picture)
			r.Original = r.Out + ".original.jpg"
		} else {
			err = jpeg.Encode(&buf, picture, &jpeg.Options{Quality: 95})
			r.Original = r.Out + ".original.png"
		}
		if err != nil {
			return err
		}
		if err = writeImageFile(r.Original, data); err != nil {
			return err
		}
		data = buf.Bytes()
	}
	if err = writeImageFile(r.Out, data); err != nil {
		return err
	}
	sidecar, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err = writeImageFile(r.Out+".json", append(sidecar, '\n')); err != nil {
		return err
	}
	if !r.Passed {
		return fmt.Errorf("checks failed, see %s.json", r.Out)
	}
	return nil
}

// Output directories belong to the caller. A fixed .tmp name could replace
// an unrelated file or follow a preexisting symlink.
func writeImageFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".peeragent-image-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func imageDirectory(m result.Metadata) (string, error) {
	if m.Agent == "codex" {
		home := codexpool.DefaultCodexHome()
		if m.Account != "" {
			pool, err := codexpool.Open()
			if err != nil {
				return "", err
			}
			home = pool.AccountDir(m.Account)
		}
		return filepath.Join(home, "generated_images", m.AgentSession), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	base := filepath.Join(home, ".gemini", "antigravity-cli")
	if m.Account != "" {
		pool, err := agypool.Open()
		if err != nil {
			return "", err
		}
		base = filepath.Join(pool.AccountDir(m.Account), gemini.AppDataDir)
	}
	return filepath.Join(base, "brain", m.AgentSession), nil
}

// Rollouts can be disabled. Prefer the tool's prompt for the selected file
// when logged, keeping the model's report as a labeled fallback.
func (r *imageRecord) readCodexLog(job jobs.Job, home, session string) {
	for _, offset := range []int{0, -1, 1} {
		day := job.CreatedAt.Local().AddDate(0, 0, offset).Format("2006/01/02")
		dir := filepath.Join(home, "sessions", day)
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), "-"+session+".jsonl") {
				continue
			}
			f, err := os.Open(filepath.Join(dir, entry.Name()))
			if err != nil {
				continue
			}
			defer f.Close()
			r.readGenerations(bufio.NewReader(f))
			return
		}
	}
}

func (r *imageRecord) readGenerations(reader *bufio.Reader) {
	calls, failures := 0, 0
	for {
		line, err := reader.ReadBytes('\n')
		if bytes.Contains(line, []byte("image_gen.generation")) {
			var event struct {
				Payload struct {
					Type string
					Item struct {
						Kind, Status, RevisedPrompt, SavedPath string
						Failure                                json.RawMessage
					}
				}
			}
			if json.Unmarshal(line, &event) == nil && event.Payload.Type == "item_completed" && event.Payload.Item.Kind == "image_gen.generation" {
				item := event.Payload.Item
				calls++
				if item.Status == "failed" {
					failures++
					if failures > len(r.Refusals) {
						reason := string(item.Failure)
						if reason == "" || reason == "null" {
							reason = "image generation failed"
						}
						r.Refusals = append(r.Refusals, reason)
					}
				} else if filepath.Base(item.SavedPath) == filepath.Base(r.Image) && item.RevisedPrompt != "" {
					r.Prompt = item.RevisedPrompt
					r.PromptSource = "codex session"
				}
			}
		}
		if err != nil {
			break
		}
	}
	if calls > 0 {
		r.Tries = calls
	}
}
