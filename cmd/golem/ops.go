package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/internal/opsbackend"
	"github.com/kstruzzieri/go-llm/internal/opsview"
)

// opsInterval is the -watch and serve collection cadence.
const opsInterval = 2 * time.Second

// runOps implements `golem ops`: a read-only view of what local backends
// report about every configured model (spec §6.1). It exits 0 whenever a
// snapshot rendered: an unreachable backend is an observation, not a failure.
func runOps(ctx context.Context, args []string, stdin io.Reader, out, errOut io.Writer) error {
	var (
		configPath string
		jsonOut    bool
		watch      bool
	)
	fs := flag.NewFlagSet("golem ops", flag.ContinueOnError)
	fs.StringVar(&configPath, "config", "", "path to models.json (default: auto-discover)")
	fs.BoolVar(&jsonOut, "json", false, "emit the opsview v1 snapshot as JSON")
	fs.BoolVar(&watch, "watch", false, "redraw every second in the terminal (requires a TTY)")
	if err := parseQuietly(fs, args, errOut); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return withLead("golem ops: ", err)
	}
	if fs.NArg() > 0 {
		return golemText("golem ops: unexpected argument (run with -help for usage)")
	}
	if jsonOut && watch {
		return golemText("golem ops: -json cannot be combined with -watch")
	}
	if watch {
		if err := opsWatchUnsupported(opsGOOS); err != nil {
			return err
		}
		fd, ok := terminalFd(out)
		if !ok {
			return golemText("golem ops: -watch needs a terminal on stdout")
		}
		src, err := newOpsSource(configPath, opsInterval)
		if err != nil {
			return opsLoadError("golem ops", err)
		}
		// SIGTERM too: its default action would exit with the alternate
		// screen active and the cursor hidden.
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		job, stopJob := watchJob()
		defer stopJob()
		return runOpsWatch(ctx, src, out, fd, realTermOps{}, os.Getenv, job)
	}
	doc, err := loadDocumentFor(configPath)
	if err != nil {
		return opsLoadError("golem ops", err)
	}
	if doc != nil {
		warnLiteralAPIKeys(errOut, nil, doc.Config())
	}
	src, _ := buildOpsSourceFromDoc(doc, 0, nil)
	view := src.view(src.tick(ctx), opsview.ModeOnce)
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(view)
	}
	width := 0
	if fd, ok := terminalFd(out); ok {
		if w, _, err := (realTermOps{}).GetSize(fd); err == nil {
			width = w
		}
	}
	return renderOpsTable(out, view, 0, width)
}

// opsLoadError reports a configuration failure by its bounded diagnostic
// only: config errors can quote a raw base_url (url.ParseRequestURI), and
// golem ops never echoes configuration text. Its text is golem's words.
func opsLoadError(prefix string, err error) error {
	if d, ok := config.DiagnosticOf(err); ok {
		facts := configDiagnosticFacts(d, err)
		facts[0] = prefix + ": models.json not loaded: " + facts[0]
		return newIndexRefusal(facts, "%s", prefix+": models.json not loaded: "+configDiagnosticText(d, err))
	}
	return golemText(prefix + ": models.json not loaded")
}

// configRemedy is golem's repair for a config failure, "" when it has none:
// its flag for a refused key reference, and for a file that is not UTF-8
// (#899) the offset config found, since golem shows no parser text and tools
// such as jq accept such a file. The offset is a number, never file content.
func configRemedy(d config.Diagnostic, err error) string {
	var bad *config.InvalidUTF8Error
	switch {
	case d.Code == config.CodeKeyReferenceRefused:
		return keyRefusalRemedy
	case d.Code == config.CodeParseError && errors.As(err, &bad):
		return "not valid UTF-8 at byte offset " + strconv.Itoa(bad.Offset) + "; fix that byte or save the file as UTF-8"
	}
	return ""
}

// configDiagnosticText is a config diagnostic's bounded words for Error():
// its code, its subject, and golem's remedy (configRemedy).
func configDiagnosticText(d config.Diagnostic, err error) string {
	msg := string(d.Code)
	if d.Subject != "" { // already control-free and bounded by config
		msg += " " + d.Subject
	}
	if remedy := configRemedy(d, err); remedy != "" {
		msg += "; " + remedy
	}
	return msg
}

// configDiagnosticFacts is a config diagnostic's one human projection (#917
// I5): its code and its subject through the console cleaner, then golem's
// remedy (configRemedy). config bounds the subject and drops controls, but
// lets line separators and mark floods through. A discovery refusal names no
// file: config's only one is a GO_LLM_CONFIG that is set but empty
// (config.discoverConfigPath), so golem names the variable and the repair.
func configDiagnosticFacts(d config.Diagnostic, err error) []string {
	if d.Code == config.CodeConfigDiscoveryInvalid {
		return []string{"GO_LLM_CONFIG is set but empty", "unset it, or set it to a models.json path"}
	}
	fact := string(d.Code)
	if d.Subject != "" {
		fact += " " + cappedField(d.Subject)
	}
	if remedy := configRemedy(d, err); remedy != "" {
		return []string{fact, remedy}
	}
	return []string{fact}
}

// terminalFd returns w's descriptor when w is a terminal.
func terminalFd(w io.Writer) (int, bool) {
	f, ok := w.(*os.File)
	if !ok || !(realTermOps{}).IsTerminal(int(f.Fd())) {
		return 0, false
	}
	return int(f.Fd()), true
}

// opsSource joins one loaded configuration to a collector.
type opsSource struct {
	cfg        configview.Snapshot
	configured []string
	revision   string
	interval   time.Duration
	clock      opsbackend.Clock
	collector  *opsbackend.Collector
}

// newOpsSource loads configuration and builds the collector without I/O to
// any backend. A configless run (auto-discovery found nothing) observes
// nothing and projects configview's not-ready snapshot.
func newOpsSource(configPath string, interval time.Duration) (*opsSource, error) {
	doc, err := loadDocumentFor(configPath)
	if err != nil {
		return nil, err
	}
	src, _ := buildOpsSourceFromDoc(doc, interval, nil)
	return src, nil
}

// buildOpsSourceFromDoc constructs an opsSource from an already-loaded Document
// (or nil when configless), returning the canonical sorted BackendSpecs copy.
// When reuse is non-nil (caller verified specs are unchanged), its collector,
// transition history and clock are kept together: the collector stamps
// observations on that clock, so a fresh one would read every observation as
// a clock jump and view would drop it.
func buildOpsSourceFromDoc(doc *config.Document, interval time.Duration, reuse *opsSource) (*opsSource, []opsbackend.BackendSpec) {
	clock := opsbackend.SystemClock()
	if reuse != nil {
		clock = reuse.clock
	}
	s := &opsSource{
		cfg:      configview.Build(modelsJSONInput(doc, configview.Inventory{})),
		interval: interval,
		clock:    clock,
	}
	var specs []opsbackend.BackendSpec
	if doc != nil {
		cfg := doc.Config()
		s.revision = doc.Revision()
		set := map[string]bool{}
		for _, m := range cfg.Models {
			set[m.Provider+"/"+m.Name] = true
		}
		s.configured = slices.Sorted(maps.Keys(set))
		for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
			p := cfg.Providers[name]
			specs = append(specs, opsbackend.BackendSpec{Provider: name, BaseURL: p.BaseURL, APIFormat: p.APIFormat, APIKey: p.APIKey})
		}
	}
	if reuse != nil {
		s.collector = reuse.collector
	} else {
		s.collector = opsbackend.NewCollector(specs, opsbackend.Options{Interval: interval, Clock: s.clock})
	}
	return s, specs
}

func (s *opsSource) tick(ctx context.Context) opsbackend.Observations { return s.collector.Tick(ctx) }

// view projects obs at the current instant. Renderers call it on every frame
// or request, so staleness and attention are judged against now, not against
// the moment of collection. A clock jump since collection drops every
// reading first.
func (s *opsSource) view(obs opsbackend.Observations, mode opsview.Mode) opsview.Snapshot {
	if obs.SkewSince(s.clock) > time.Second {
		obs = obs.Dropped()
	}
	return opsview.Build(opsview.Input{
		Config: s.cfg, Configured: s.configured, Revision: s.revision, Observations: obs,
		Now: s.clock.Wall(), NowMono: s.clock.Mono(), Mode: mode, Interval: s.interval,
	})
}
