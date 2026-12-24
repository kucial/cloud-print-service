package render

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Zebrash caches a full FreeType glyph atlas per SVG font size globally,
// without eviction. Its PDF backend also modifies shared font data while
// subsetting. Scope both to one render by re-executing this binary.
const vectorWorkerArg = "--cps-internal-zebrash-vector"

// Dispatch before the host application's main (including in tests). Only our
// private argv[0] and argument together select the worker. ZPL goes over stdin.
func init() {
	if len(os.Args) != 3 || os.Args[0] != "cps-vector-worker" || os.Args[1] != vectorWorkerArg {
		return
	}
	if err := runVectorWorker(os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runVectorWorker(options string) error {
	var opts Options
	if err := json.Unmarshal([]byte(options), &opts); err != nil {
		return err
	}
	if opts.Format != "svg" && opts.Format != "pdf" {
		return fmt.Errorf("invalid vector format")
	}
	if err := opts.ValidateSize(); err != nil {
		return err
	}
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	img, err := NewZebrash().renderLocal(context.Background(), string(data), opts.withDefaults())
	if err != nil {
		return err
	}
	// Image excludes Source and Data from JSON. Send the image as raw bytes
	// after the metadata line to avoid a second, base64-encoded image.
	if err := json.NewEncoder(os.Stdout).Encode(img); err != nil {
		return err
	}
	_, err = os.Stdout.Write(img.Data)
	return err
}

func renderVector(ctx context.Context, zpl string, opts Options) (Image, error) {
	exe, err := os.Executable()
	if err != nil {
		return Image{}, err
	}
	opts.Label = "" // gallery metadata is not needed by the drawer
	options, err := json.Marshal(opts)
	if err != nil {
		return Image{}, err
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, vectorWorkerArg, string(options))
	cmd.Args[0] = "cps-vector-worker"
	cmd.Stdin = strings.NewReader(zpl)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return Image{}, ctx.Err()
		}
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 && len(exit.Stderr) > 0 {
			return Image{}, fmt.Errorf("%s: %s", opts.Format, truncate(string(exit.Stderr), 512))
		}
		return Image{}, fmt.Errorf("%s worker: %w", opts.Format, err)
	}
	header, data, ok := bytes.Cut(out, []byte{'\n'})
	var img Image
	if !ok || json.Unmarshal(header, &img) != nil || img.Format != opts.Format || len(data) == 0 {
		return Image{}, fmt.Errorf("invalid vector worker response")
	}
	img.Source, img.Data = zpl, data
	img.DurationMS = time.Since(start).Milliseconds()
	return img, nil
}
