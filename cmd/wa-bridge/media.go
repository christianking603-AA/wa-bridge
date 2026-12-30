package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"wabridge/internal/media"
	logstore "wabridge/internal/store"
)

// Where deploy/install.sh puts the speech runtime and model.
const whisperRoot = "/opt/wa-bridge/whisper"

func cmdMediaWorker(args []string) error {
	fs := flag.NewFlagSet("media-worker", flag.ExitOnError)
	var c common
	c.register(fs)
	threads := fs.Int("threads", 6, "CPU threads for speech to text")
	root := fs.String("whisper", whisperRoot, "speech bundle folder (venv, model, transcribe.py)")
	maxMin := fs.Int("max-minutes", 120, "longest stretch of a recording to transcribe")
	fs.Parse(args)
	if err := checkPrivate(c.data); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st, err := logstore.Open(ctx, c.cfg().LogDBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	lg := log.New(os.Stdout, "", log.LstdFlags|log.LUTC)
	w := &media.Worker{
		Store: st, DataDir: c.data, Tools: media.DefaultTools(), Log: lg, MaxSeconds: *maxMin * 60,
		Whisper: &media.Whisper{Python: filepath.Join(*root, "venv", "bin", "python"), Script: filepath.Join(*root, "transcribe.py"),
			Model: filepath.Join(*root, "model"), Threads: *threads},
	}
	lg.Printf("[media] worker started (offline; %d threads for speech)", *threads)
	return w.Run(ctx)
}

func cmdMediaRedo(args []string) error {
	fs := flag.NewFlagSet("media-redo", flag.ExitOnError)
	var c common
	c.register(fs)
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("say which: failed, waiting or all")
	}
	prefix := ""
	switch fs.Arg(0) {
	case "failed", "waiting":
		prefix = fs.Arg(0)
	case "all":
	default:
		return errors.New("say which: failed, waiting or all")
	}
	if err := checkPrivate(c.data); err != nil {
		return err
	}
	ctx := context.Background()
	st, err := logstore.Open(ctx, c.cfg().LogDBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	n, err := st.ResetMediaText(ctx, prefix)
	if err != nil {
		return err
	}
	fmt.Printf("%d attachments queued again for the media worker\n", n)
	return nil
}
