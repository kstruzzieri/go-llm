package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kstruzzieri/go-llm/internal/opsbackend"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/workbenchhttp"
)

const workbenchShutdownHardLimit = 5 * time.Second

// workbenchDeps holds injectable terminal and timing seams so cross-platform
// unit tests can exercise TTY refusal, stdin rotation/revocation, blocked
// reads, and shutdown cutoffs without OS-specific PTY plumbing.
type workbenchDeps struct {
	outIsTTY       func(io.Writer) bool
	inIsTTY        func(io.Reader) bool
	interval       time.Duration
	gracefulWindow time.Duration
}

func defaultWorkbenchDeps() workbenchDeps {
	ops := realTermOps{}
	return workbenchDeps{
		outIsTTY:       func(w io.Writer) bool { return isTermValue(w, ops) },
		inIsTTY:        func(r io.Reader) bool { return isTermValue(r, ops) },
		interval:       opsInterval,
		gracefulWindow: workbenchhttp.DefaultGracefulShutdownWindow,
	}
}

func isTermValue(v any, ops termOps) bool {
	f, ok := v.(*os.File)
	if !ok {
		return false
	}
	return ops.IsTerminal(int(f.Fd()))
}

// workbenchOpsProvider serves cached collector observations projected against
// the current wall and monotonic clocks without ever triggering backend I/O
// inside an HTTP handler.
type workbenchOpsProvider struct {
	src *opsSource
	obs atomic.Pointer[opsbackend.Observations]
}

func (p *workbenchOpsProvider) store(obs opsbackend.Observations) {
	p.obs.Store(&obs)
}

func (p *workbenchOpsProvider) OpsSnapshot() opsview.Snapshot {
	obs := p.obs.Load()
	if obs == nil {
		return p.src.view(p.src.collector.InitialObservations(), opsview.ModeServe)
	}
	return p.src.view(*obs, opsview.ModeServe)
}

// runWorkbench implements `golem workbench`: the foreground, read-only,
// loopback browser host for Golem Workbench (ADR-0001, ADR-0002).
func runWorkbench(ctx context.Context, args []string, stdin io.Reader, out, errOut io.Writer) error {
	var configPath string
	fs := flag.NewFlagSet("golem workbench", flag.ContinueOnError)
	fs.StringVar(&configPath, "config", "", "path to models.json (default: auto-discover)")
	if err := parseQuietly(fs, args, errOut); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return withLead("golem workbench: ", err)
	}
	if fs.NArg() > 0 {
		return golemText("golem workbench: unexpected argument (run with -help for usage)")
	}
	return runWorkbenchWithDeps(ctx, configPath, stdin, out, errOut, defaultWorkbenchDeps())
}

func runWorkbenchWithDeps(ctx context.Context, configPath string, stdin io.Reader, out, errOut io.Writer, deps workbenchDeps) error {
	if deps.outIsTTY == nil {
		deps.outIsTTY = defaultWorkbenchDeps().outIsTTY
	}
	if deps.inIsTTY == nil {
		deps.inIsTTY = defaultWorkbenchDeps().inIsTTY
	}
	if deps.interval <= 0 {
		deps.interval = opsInterval
	}
	if deps.gracefulWindow <= 0 {
		deps.gracefulWindow = workbenchhttp.DefaultGracefulShutdownWindow
	}

	if !deps.outIsTTY(out) {
		return golemText("golem workbench: needs a terminal on stdout so the capability link is never logged")
	}

	src, err := newOpsSource(configPath, deps.interval)
	if err != nil {
		return opsLoadError("golem workbench", err)
	}

	prov := &workbenchOpsProvider{src: src}
	// Publish initial configured backend classifications immediately so first
	// paint never waits on tick 1 and never reports zero-value timing_uncertain.
	prov.store(src.collector.InitialObservations())

	srv, err := workbenchhttp.New(workbenchhttp.Options{
		Provider:       prov,
		GracefulWindow: deps.gracefulWindow,
	})
	if err != nil {
		return newIndexRefusal([]string{withErrno("the workbench could not listen on a loopback port", err)}, "golem workbench: %w", err)
	}

	link, err := srv.MintLaunchURL()
	if err != nil {
		_ = srv.Shutdown(context.Background())
		return newIndexRefusal([]string{withErrno("a launch link could not be minted", err)}, "golem workbench: %w", err)
	}

	runCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	runCtx, cancel := context.WithCancel(runCtx)
	defer cancel()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Run()
		cancel()
	}()

	linkPrinted := make(chan struct{})
	collectDone := make(chan struct{})
	go func() {
		defer close(collectDone)
		select {
		case <-runCtx.Done():
		case <-linkPrinted:
			if runCtx.Err() == nil {
				runWorkbenchCollector(runCtx, src, prov, deps.interval)
			}
		}
	}()

	interactive := stdin != nil && deps.inIsTTY(stdin)
	instructions := "single use, expires in 2 min; restart workbench for a new link; Ctrl-C stops"
	if interactive {
		instructions = "single use, expires in 2 min; Enter prints a new link; r + Enter revokes all sessions; Ctrl-C stops"
	}

	// One goroutine owns all terminal output. Inherited terminal descriptors do
	// not always support write deadlines. Shutdown must still close HTTP and
	// revoke capabilities if the terminal stops draining an in-progress write.
	terminalDone := make(chan struct{})
	terminalErr := make(chan error, 1)
	go func() {
		defer close(terminalDone)
		writeLine := func(s string) error {
			if err := runCtx.Err(); err != nil {
				return err
			}
			_, err := io.WriteString(out, s)
			return err
		}
		action, failed := "write launch link", "the launch link could not be written"
		err := writeLine(link + "\n" + instructions + "\n")
		if err == nil {
			close(linkPrinted)
			if interactive && runCtx.Err() == nil {
				action, failed = "write terminal output", "the workbench's terminal output could not be written"
				lines := make(chan string)
				go readWorkbenchCommands(runCtx, stdin, lines)
				err = runWorkbenchControls(runCtx, lines, srv, writeLine)
			}
		}
		if err != nil && runCtx.Err() == nil {
			terminalErr <- newIndexRefusal([]string{withErrno(failed, err)}, "golem workbench: %s: %w", action, err)
			cancel()
		}
	}()

	<-runCtx.Done()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), workbenchShutdownHardLimit)
	defer shutCancel()
	shutErr := srv.Shutdown(shutCtx)
	srv.RevokeAll()
	serr := <-serveErr
	<-collectDone

	// Interrupt and join an outstanding write when the descriptor supports it.
	// Otherwise the sole write already in progress ends with the CLI process.
	// The reader never writes, and the output owner checks cancellation before
	// starting another write.
	select {
	case <-terminalDone:
	default:
		if d, ok := out.(interface{ SetWriteDeadline(time.Time) error }); ok && d.SetWriteDeadline(time.Now()) == nil {
			select {
			case <-terminalDone:
				_ = d.SetWriteDeadline(time.Time{})
			case <-shutCtx.Done():
			}
		}
	}

	select {
	case err := <-terminalErr:
		return err
	default:
	}
	if err := errors.Join(serr, shutErr); err != nil {
		return fmt.Errorf("golem workbench: %w", err)
	}
	return nil
}

func runWorkbenchCollector(ctx context.Context, src *opsSource, prov *workbenchOpsProvider, interval time.Duration) {
	if obs := src.tick(ctx); ctx.Err() == nil {
		prov.store(obs)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			if obs := src.tick(ctx); ctx.Err() == nil {
				prov.store(obs)
			}
		}
	}
}

// readWorkbenchCommands may remain blocked in a terminal read until process
// exit. It never accesses the server or terminal output.
func readWorkbenchCommands(ctx context.Context, stdin io.Reader, lines chan<- string) {
	defer close(lines)
	br := bufio.NewReader(stdin)
	for ctx.Err() == nil {
		line, err := readWorkbenchLine(br)
		if err != nil {
			return
		}
		select {
		case lines <- line:
		case <-ctx.Done():
			return
		}
	}
}

func runWorkbenchControls(ctx context.Context, lines <-chan string, srv *workbenchhttp.Server, writeLine func(string) error) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok || ctx.Err() != nil {
				return nil
			}
			switch line {
			case "":
				link, err := srv.MintLaunchURL()
				if err != nil {
					link = "failed to mint new launch link"
				}
				if err := writeLine(link + "\n"); err != nil {
					return err
				}
			case "r":
				srv.RevokeAll()
				if err := writeLine("all sessions revoked; press Enter for a new link\n"); err != nil {
					return err
				}
			}
		}
	}
}

// readWorkbenchLine reads one newline-terminated line, stripping trailing \r\n
// or \n and discarding excess bytes past 1 KiB without failing on huge pastes.
// An EOF without a terminating '\n' returns io.EOF so unterminated input never
// rotates links or revokes sessions.
func readWorkbenchLine(br *bufio.Reader) (string, error) {
	const maxStored = 1024
	var (
		b        strings.Builder
		overflow bool
	)
	for {
		frag, err := br.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return "", err
		}
		if b.Len() < maxStored {
			take := min(len(frag), maxStored-b.Len())
			b.Write(frag[:take])
			if take < len(frag) {
				overflow = true
			}
		} else if len(frag) > 0 {
			overflow = true
		}
		if err == nil {
			if overflow {
				return "<oversized>", nil
			}
			s := strings.TrimSuffix(b.String(), "\n")
			s = strings.TrimSuffix(s, "\r")
			return s, nil
		}
	}
}
