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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/configproj"
	"github.com/kstruzzieri/go-llm/internal/opsbackend"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/runview"
	"github.com/kstruzzieri/go-llm/internal/workbenchfmt"
	"github.com/kstruzzieri/go-llm/internal/workbenchhttp"
)

const workbenchShutdownHardLimit = 5 * time.Second

// workbenchDeps holds injectable terminal, timing, and read-only path seams so
// cross-platform unit tests can exercise TTY refusal, stdin rotation/revocation,
// reload generation fencing, and privacy sentinels cleanly.
type workbenchDeps struct {
	outIsTTY       func(io.Writer) bool
	inIsTTY        func(io.Reader) bool
	interval       time.Duration
	reloadInterval time.Duration
	gracefulWindow time.Duration

	// Optional read-only projection overrides (empty/nil uses host defaults).
	dataDirBase   string
	workspaceRoot string
	storeRoot     string
	commandsDir   string
	consultPath   string
	consultAbsent bool
	lookupEnv     func(string) (string, bool)
	loadDoc       func(string) (*config.Document, error)
	storedKeys    func(*config.Document) map[string]bool
}

func defaultWorkbenchDeps() workbenchDeps {
	ops := realTermOps{}
	return workbenchDeps{
		outIsTTY:       func(w io.Writer) bool { return isTermValue(w, ops) },
		inIsTTY:        func(r io.Reader) bool { return isTermValue(r, ops) },
		interval:       opsInterval,
		reloadInterval: opsInterval,
		gracefulWindow: workbenchhttp.DefaultGracefulShutdownWindow,
		workspaceRoot:  ".",
		loadDoc:        loadDocumentFor,
	}
}

func isTermValue(v any, ops termOps) bool {
	f, ok := v.(*os.File)
	if !ok {
		return false
	}
	return ops.IsTerminal(int(f.Fd()))
}

// workbenchState is one immutable generation-fenced bundle joining active
// configuration, revision, backend specs, opsSource, latest observations, and
// bounded diagnostics. Published atomically via atomic.Pointer so HTTP handlers
// never see torn config/observation combinations.
type workbenchState struct {
	gen          uint64
	originSource config.OriginSource
	originPath   string
	revision     string
	specs        []opsbackend.BackendSpec
	doc          *config.Document
	storedKeys   map[string]bool
	src          *opsSource
	obs          opsbackend.Observations
	reloadDiag   *configproj.ReloadDiagnostic
	readOnlyDiag *config.Diagnostic
}

// workbenchOpsProvider serves cached collector observations and read-only
// Runs/Config projections backed by an atomic generation-fenced workbenchState.
type workbenchOpsProvider struct {
	mu         sync.Mutex
	state      atomic.Pointer[workbenchState]
	tickCancel context.CancelFunc
	tickCtx    context.Context
	parentCtx  context.Context
	resyncCh   chan struct{}
	interval   time.Duration

	runReader  *runview.Reader
	cfgInput   configproj.Input
	storedKeys func(*config.Document) map[string]bool
}

func newWorkbenchProvider(parentCtx context.Context, doc *config.Document, deps workbenchDeps) *workbenchOpsProvider {
	src, specs := buildOpsSourceFromDoc(doc, deps.interval, nil)
	originSource, originPath, revision, readOnlyDiag := docIdentity(doc)
	tctx, tcancel := context.WithCancel(parentCtx)

	wsRoot := deps.workspaceRoot
	if wsRoot == "" {
		wsRoot = "."
	}
	p := &workbenchOpsProvider{
		storedKeys: deps.storedKeys,
		tickCancel: tcancel,
		tickCtx:    tctx,
		parentCtx:  parentCtx,
		resyncCh:   make(chan struct{}, 1),
		interval:   deps.interval,
		runReader: runview.NewReader(runview.Options{
			DataDirBase:   deps.dataDirBase,
			WorkspaceRoot: wsRoot,
		}),
		cfgInput: configproj.Input{
			StoreRoot:     deps.storeRoot,
			CommandsDir:   deps.commandsDir,
			ConsultPath:   deps.consultPath,
			ConsultAbsent: deps.consultAbsent,
			LookupEnv:     deps.lookupEnv,
		},
	}
	var stored map[string]bool
	if p.storedKeys != nil {
		stored = p.storedKeys(doc)
	}
	p.state.Store(&workbenchState{
		gen:          1,
		storedKeys:   stored,
		originSource: originSource,
		originPath:   originPath,
		revision:     revision,
		specs:        specs,
		doc:          doc,
		src:          src,
		obs:          src.collector.InitialObservations(),
		readOnlyDiag: readOnlyDiag,
	})
	return p
}

func docIdentity(doc *config.Document) (config.OriginSource, string, string, *config.Diagnostic) {
	if doc == nil {
		return "", "", "", nil
	}
	origin := doc.Origin()
	var roDiag *config.Diagnostic
	if d, ro := doc.ReadOnly(); ro {
		cp := d
		roDiag = &cp
	}
	return origin.Source, origin.Path, doc.Revision(), roDiag
}

func (p *workbenchOpsProvider) snapshotTickTarget() (uint64, *opsSource, context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.state.Load()
	return st.gen, st.src, p.tickCtx
}

// commitObservations publishes obs only when the active generation still matches
// tickGen, discarding any late or blocked tick from a superseded generation.
func (p *workbenchOpsProvider) commitObservations(tickGen uint64, obs opsbackend.Observations) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.state.Load()
	if cur == nil || cur.gen != tickGen {
		return false
	}
	next := *cur
	next.obs = obs
	p.state.Store(&next)
	return true
}

// applyReloadResult atomically reconciles a freshly loaded Document (or bounded
// load error) against the current generation:
//   - err == nil ALWAYS clears reloadDiag (even when reverting to an identical
//     revision R1 after a failed edit).
//   - Changed doc with identical backend specs reuses the existing Collector
//     and the clock it stamps with (preserving 20-transition residency
//     history) while bumping gen++.
//   - Changed backend specs constructs a fresh Collector, cancels the prior
//     generation's tickCtx, bumps gen++, resets initial observations, and
//     signals an immediate resync tick.
//   - err != nil preserves last-good (gen, src, doc, obs) and attaches a
//     bounded path-free reloadDiag.
func (p *workbenchOpsProvider) applyReloadResult(doc *config.Document, err error) (resynced bool) {
	// Only the reloader changes document identity. Resolve outside the tick
	// lock, once per changed generation, never in a browser request.
	newSource, newPath, newRev, newRODiag := docIdentity(doc)
	prev := p.state.Load()
	var stored map[string]bool
	if err == nil && p.storedKeys != nil && (newSource != prev.originSource || newPath != prev.originPath || newRev != prev.revision) {
		stored = p.storedKeys(doc)
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	cur := p.state.Load()
	if err != nil {
		diag := boundedReloadDiagnostic(err)
		if cur.reloadDiag != nil && *cur.reloadDiag == diag {
			return false
		}
		next := *cur
		next.reloadDiag = &diag
		p.state.Store(&next)
		return false
	}

	if newSource == cur.originSource && newPath == cur.originPath && newRev == cur.revision {
		if cur.reloadDiag != nil {
			next := *cur
			next.reloadDiag = nil
			p.state.Store(&next)
		}
		return false
	}

	// Build candidate specs to check whether collector history can be preserved.
	var newSpecs []opsbackend.BackendSpec
	if doc != nil {
		cfg := doc.Config()
		names := make([]string, 0, len(cfg.Providers))
		for name := range cfg.Providers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			pr := cfg.Providers[name]
			newSpecs = append(newSpecs, opsbackend.BackendSpec{Provider: name, BaseURL: pr.BaseURL, APIFormat: pr.APIFormat, APIKey: pr.APIKey})
		}
	}

	nextGen := cur.gen + 1
	if slices.Equal(cur.specs, newSpecs) && cur.src != nil {
		newSrc, canonSpecs := buildOpsSourceFromDoc(doc, p.interval, cur.src)
		p.state.Store(&workbenchState{
			gen:          nextGen,
			storedKeys:   stored,
			originSource: newSource,
			originPath:   newPath,
			revision:     newRev,
			specs:        canonSpecs,
			doc:          doc,
			src:          newSrc,
			obs:          cur.obs,
			reloadDiag:   nil,
			readOnlyDiag: newRODiag,
		})
		return false
	}

	// Backend specs changed: cancel superseded tick context and spin up a fresh collector.
	if p.tickCancel != nil {
		p.tickCancel()
	}
	p.tickCtx, p.tickCancel = context.WithCancel(p.parentCtx)
	newSrc, canonSpecs := buildOpsSourceFromDoc(doc, p.interval, nil)
	p.state.Store(&workbenchState{
		gen:          nextGen,
		storedKeys:   stored,
		originSource: newSource,
		originPath:   newPath,
		revision:     newRev,
		specs:        canonSpecs,
		doc:          doc,
		src:          newSrc,
		obs:          newSrc.collector.InitialObservations(),
		reloadDiag:   nil,
		readOnlyDiag: newRODiag,
	})
	select {
	case p.resyncCh <- struct{}{}:
	default:
	}
	return true
}

func (p *workbenchOpsProvider) closeTicks() {
	p.mu.Lock()
	cancel := p.tickCancel
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func boundedReloadDiagnostic(err error) configproj.ReloadDiagnostic {
	if d, ok := config.DiagnosticOf(err); ok {
		return configproj.ReloadDiagnostic{
			Code:    string(d.Code),
			Subject: workbenchfmt.Selector(d.Subject),
		}
	}
	return configproj.ReloadDiagnostic{Code: "io"}
}

func (p *workbenchOpsProvider) OpsSnapshot() opsview.Snapshot {
	st := p.state.Load()
	return st.src.view(st.obs, opsview.ModeServe)
}

func (p *workbenchOpsProvider) OpsConfigNotice() *opsview.ConfigNoticeDisplay {
	st := p.state.Load()
	if st.reloadDiag != nil {
		msg := "Latest models.json edit failed (" + st.reloadDiag.Code
		if st.reloadDiag.Subject != "" {
			msg += " " + st.reloadDiag.Subject
		}
		msg += "); serving last-good configuration."
		return &opsview.ConfigNoticeDisplay{
			Tone:    "warn",
			Code:    st.reloadDiag.Code,
			Subject: st.reloadDiag.Subject,
			Message: msg,
		}
	}
	if st.readOnlyDiag != nil {
		return &opsview.ConfigNoticeDisplay{
			Tone:    "warn",
			Code:    string(st.readOnlyDiag.Code),
			Subject: workbenchfmt.Selector(st.readOnlyDiag.Subject),
			Message: "Active models.json has duplicate JSON keys (" + string(st.readOnlyDiag.Code) + "); treated as read-only.",
		}
	}
	return nil
}

func (p *workbenchOpsProvider) RunsSnapshot(ctx context.Context) runview.Snapshot {
	return p.runReader.Snapshot(ctx, p.OpsSnapshot())
}

func (p *workbenchOpsProvider) ConfigSnapshot(ctx context.Context) configproj.Snapshot {
	st := p.state.Load()
	in := p.cfgInput
	in.Doc = st.doc
	in.ActiveStoredKeys = st.storedKeys
	in.ReloadDiagnostic = st.reloadDiag
	in.Ops = st.src.view(st.obs, opsview.ModeServe)
	return configproj.Build(ctx, in)
}

// runWorkbench implements `golem workbench`: the foreground, read-only,
// loopback browser host for Golem Workbench (ADR-0001, ADR-0002).
func runWorkbench(ctx context.Context, args []string, stdin io.Reader, out, errOut io.Writer) error {
	return runWorkbenchCommand(ctx, args, stdin, out, errOut, defaultWorkbenchDeps())
}

func runWorkbenchCommand(ctx context.Context, args []string, stdin io.Reader, out, errOut io.Writer, deps workbenchDeps) error {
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
	return runWorkbenchWithDeps(ctx, configPath, stdin, out, errOut, deps)
}

func runWorkbenchWithDeps(ctx context.Context, configPath string, stdin io.Reader, out, errOut io.Writer, deps workbenchDeps) error {
	defaults := defaultWorkbenchDeps()
	if deps.outIsTTY == nil {
		deps.outIsTTY = defaults.outIsTTY
	}
	if deps.inIsTTY == nil {
		deps.inIsTTY = defaults.inIsTTY
	}
	if deps.interval <= 0 {
		deps.interval = opsInterval
	}
	if deps.reloadInterval <= 0 {
		deps.reloadInterval = deps.interval
	}
	if deps.gracefulWindow <= 0 {
		deps.gracefulWindow = workbenchhttp.DefaultGracefulShutdownWindow
	}
	if deps.loadDoc == nil {
		deps.loadDoc = loadDocumentFor
	}

	if !deps.outIsTTY(out) {
		return golemText("golem workbench: needs a terminal on stdout so the capability link is never logged")
	}

	doc, err := deps.loadDoc(configPath)
	if err != nil {
		return opsLoadError("golem workbench", err)
	}

	runCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	runCtx, cancel := context.WithCancel(runCtx)
	defer cancel()

	prov := newWorkbenchProvider(runCtx, doc, deps)
	defer prov.closeTicks()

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
				runWorkbenchCollector(runCtx, prov, deps.interval)
			}
		}
	}()

	reloadDone := make(chan struct{})
	go func() {
		defer close(reloadDone)
		select {
		case <-runCtx.Done():
		case <-linkPrinted:
			if runCtx.Err() == nil {
				runWorkbenchReloader(runCtx, configPath, deps.loadDoc, prov, deps.reloadInterval)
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
	prov.closeTicks()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), workbenchShutdownHardLimit)
	defer shutCancel()
	shutErr := srv.Shutdown(shutCtx)
	srv.RevokeAll()
	serr := <-serveErr
	<-collectDone
	<-reloadDone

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

func runWorkbenchCollector(ctx context.Context, prov *workbenchOpsProvider, interval time.Duration) {
	doTick := func() {
		tickGen, src, tickCtx := prov.snapshotTickTarget()
		if ctx.Err() != nil || tickCtx.Err() != nil {
			return
		}
		obs := src.tick(tickCtx)
		if ctx.Err() == nil && tickCtx.Err() == nil {
			prov.commitObservations(tickGen, obs)
		}
	}
	doTick()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-prov.resyncCh:
			doTick()
		case <-ticker.C:
			doTick()
		}
	}
}

func runWorkbenchReloader(ctx context.Context, configPath string, loadDoc func(string) (*config.Document, error), prov *workbenchOpsProvider, interval time.Duration) {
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
			doc, err := loadDoc(configPath)
			if ctx.Err() != nil {
				return
			}
			prov.applyReloadResult(doc, err)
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
