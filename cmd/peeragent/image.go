package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/codexpool"
	"github.com/nklisch/peeragent/internal/gemini"
	"github.com/nklisch/peeragent/internal/input"
	"github.com/nklisch/peeragent/internal/jobs"
)

type imageProvider struct {
	model, program, group, tool string
}

// Keep use preferences together. Account availability decides other requests,
// with the first provider in the list winning a tie.
var imageRouting = struct {
	transparent, largest string
	byCapacity           []string
}{
	transparent: "codex", largest: "codex", byCapacity: []string{"gemini", "codex"},
}

var imageProviders = map[string]imageProvider{
	"gemini": {"neon", "agy", gemini.QuotaGroupGemini, "Invoke the image-generator subagent. Have it call generate_image with ImagePaths for sources and AspectRatio for framing. Ask it to return the exact inner Prompt and saved JPEG path in brain, including any refusals."},
	"codex":  {"astra", "codex", codexpool.QuotaGroupCodex, "Call image_gen.imagegen (tools.image_gen__imagegen), using referenced_image_paths for sources and transparent_background as requested. Return the generated_images PNG path."},
}

func parseCommand(args []string) (input.Request, error) {
	if len(args) == 0 || args[0] != "image" {
		return input.Parse(args, os.Stdin, os.Getwd)
	}
	spec := jobs.ImageSpec{Sources: []string{}, Checks: []string{}}
	flags := flag.NewFlagSet("image", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	provider := flags.String("agent", "", "")
	file := flags.String("prompt-file", "", "")
	async := flags.Bool("async", false, "")
	largest := flags.Bool("largest", false, "")
	flags.StringVar(&spec.Out, "out", "", "")
	flags.StringVar(&spec.Shape, "shape", "", "")
	flags.BoolVar(&spec.Transparent, "transparent", false, "")
	flags.Func("ref", "", func(path string) error {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if err := validateSource(absolute); err != nil {
			return err
		}
		spec.Sources = append(spec.Sources, absolute)
		return nil
	})
	flags.Func("check", "", func(check string) error {
		if strings.TrimSpace(check) == "" {
			return errors.New("empty check")
		}
		spec.Checks = append(spec.Checks, check)
		return nil
	})
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return input.Request{Help: true}, nil
		}
		return input.Request{}, err
	}
	if spec.Out == "" || imageFormat(spec.Out) == "" {
		return input.Request{}, errors.New("image --out needs a .png, .jpg or .jpeg path")
	}
	out, err := filepath.Abs(spec.Out)
	if err != nil {
		return input.Request{}, err
	}
	spec.Out = out
	if spec.Transparent && imageFormat(out) != "png" {
		return input.Request{}, errors.New("JPEG cannot hold transparency. Use --out FILE.png")
	}
	switch spec.Shape {
	case "", "square", "wide", "tall":
	default:
		return input.Request{}, errors.New("--shape must be square, wide or tall")
	}
	if (*file == "" && flags.NArg() == 0) || (*file != "" && flags.NArg() > 0) {
		return input.Request{}, errors.New("image needs either TEXT or --prompt-file F")
	}
	text := strings.Join(flags.Args(), " ")
	if *file != "" {
		data, err := os.ReadFile(*file)
		if err != nil {
			return input.Request{}, err
		}
		text = string(data)
	}
	if strings.TrimSpace(text) == "" {
		return input.Request{}, errors.New("empty image brief")
	}
	if *provider == "" {
		name, reason := chooseImageProvider(spec.Transparent, *largest)
		fmt.Fprintf(os.Stderr, "image: %s — %s\n", name, reason)
		*provider = name
	}
	p, ok := imageProviders[*provider]
	if !ok {
		return input.Request{}, errors.New("image --agent must be codex or gemini")
	}
	if *provider == "gemini" && spec.Transparent {
		return input.Request{}, errors.New("Gemini makes no transparent background. Use --agent codex, or a flat background and cut it out")
	}
	if *provider == "gemini" && *largest {
		return input.Request{}, errors.New("use --agent codex for the largest native size")
	}
	brief := imageBrief(p, spec, text)
	req, err := input.Parse([]string{"--agent", *provider, "--model", p.model, "--no-preamble", "--", brief}, nil, os.Getwd)
	req.Async = *async
	req.Image = &spec
	return req, err
}

func imageBrief(p imageProvider, spec jobs.ImageSpec, text string) string {
	sources, _ := json.Marshal(spec.Sources)
	checks, _ := json.Marshal(spec.Checks)
	return fmt.Sprintf(`Make one picture with your built-in image tool only. Leave files where the tool puts them. No other file changes.
%s
Inspect these sources first, in order, and supply them to the tool: %s
Framing: %s. Transparent background: %t. Use maximum native resolution.
Write a self-contained prompt from the brief. Inspect each result against the brief and these checks in order: %s
Stop on success. On a failed check, correct the prompt and try again. At most three image generation attempts total, counting any attempts within the subagent and any refusals. Stop on refusal and quote the reason.
Return only one JSON object, no markdown. Report the chosen image's absolute path, exact prompt sent to the image tool, total calls, refusal messages, one observation per listed check and overall verdict. If no image, use empty path and passed=false.
{"image":"","prompt":"","tries":1,"refusals":[],"observations":[],"passed":true}
Brief:
%s`, p.tool, sources, map[string]string{"": "as briefed", "wide": "wide 16:9", "tall": "tall 9:16", "square": "square 1:1"}[spec.Shape], spec.Transparent, checks, text)
}

func chooseImageProvider(transparent, largest bool) (string, string) {
	if transparent {
		return imageRouting.transparent, "transparent background requested"
	}
	if largest {
		return imageRouting.largest, "largest native size requested"
	}
	best, reason, score := "codex", "no known ready account, trying the default", -1
	for _, name := range imageRouting.byCapacity {
		p := imageProviders[name]
		if _, err := exec.LookPath(p.program); err != nil {
			continue
		}
		status, err := imagePool(name)
		ready := 0
		for _, g := range status.Groups {
			if g.Group == p.group {
				ready = g.Ready
			}
		}
		rank := ready + 1
		why := fmt.Sprintf("%d ready accounts for %s", ready, p.model)
		if err != nil || len(status.Accounts) == 0 {
			rank = 1
			why = "installed with unconfirmed account capacity"
		} else if ready == 0 {
			rank = 0
		}
		if rank > score {
			best, reason, score = name, why, rank
		}
	}
	return best, reason
}

func imagePool(name string) (accountpool.Status, error) {
	if name == "gemini" {
		s, err := agypool.Open()
		if err != nil {
			return accountpool.Status{}, err
		}
		return s.Snapshot(time.Now())
	}
	s, err := codexpool.Open()
	if err != nil {
		return accountpool.Status{}, err
	}
	return s.Snapshot(time.Now())
}
