package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/kstruzzieri/go-llm/provider"
)

const (
	destinationsSubcommandUsage = "golem destinations: usage: golem destinations [list | revoke <id> | clear]"
	destinationsSlashUsage      = "usage: /destinations [list | revoke <id> | clear]"
)

// destinationsHelp is what golem destinations -h prints: the subcommand has no
// flags, so the flag package's own usage would be an empty header.
const destinationsHelp = `Usage of golem destinations:
  golem destinations [list]
      list the remote model destinations remembered with "a"
  golem destinations revoke <id>
      forget one of them
  golem destinations clear
      forget all of them, or reset a store golem cannot read
A golem session that is already running keeps its access; use /destinations there.
`

// runDestinations implements `golem destinations list | revoke <id> | clear`
// without any network I/O. Flag parse failures never echo argv values.
func runDestinations(ctx context.Context, args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("golem destinations", flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = io.WriteString(fs.Output(), destinationsHelp)
	}
	if err := parseQuietly(fs, args, errOut); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return withLead("golem destinations: ", err)
	}
	pos := fs.Args()
	store, err := newDestinationTrustStore(os.Getenv, "")
	if err != nil {
		return destinationTrustCommandRefusal("golem destinations: ", err)
	}
	if len(pos) == 0 || (len(pos) == 1 && pos[0] == "list") {
		records, err := store.List(ctx)
		if err != nil {
			return destinationTrustCommandRefusal("golem destinations: ", err)
		}
		writeSavedDestinations(out, records)
		return nil
	}
	switch pos[0] {
	case "revoke":
		if len(pos) != 2 {
			return golemText(destinationsSubcommandUsage)
		}
		id := pos[1]
		if !isValidDestTrustID(id) {
			return golemText("golem destinations: invalid destination id (expected 16 lowercase hex characters)")
		}
		removed, found, err := store.Revoke(ctx, id)
		if err != nil {
			return destinationTrustCommandRefusal("golem destinations: ", err)
		}
		if !found {
			return golemText("golem destinations: saved destination not found")
		}
		_, _ = fmt.Fprintf(out, "revoked saved destination %s (%s %s)\n", removed.ID, destinationName(removed.Provider), formatRecordBaseURL(removed))
		return nil
	case "clear":
		if len(pos) != 1 {
			return golemText(destinationsSubcommandUsage)
		}
		count, cleared, err := store.Clear(ctx)
		if err != nil {
			return destinationTrustCommandRefusal("golem destinations: ", err)
		}
		if !cleared {
			_, _ = fmt.Fprintln(out, "saved destinations: none")
			return nil
		}
		if count > 0 {
			_, _ = fmt.Fprintf(out, "saved destinations cleared (%d removed)\n", count)
		} else {
			_, _ = fmt.Fprintln(out, "saved destinations cleared")
		}
		return nil
	default:
		return golemText(destinationsSubcommandUsage)
	}
}

func destinationTrustCommandRefusal(lead string, err error) error {
	if d := describeFailure(err); d.recognized() {
		return withLead(lead, err)
	}
	return newIndexRefusal(
		[]string{
			"the saved destination trust store could not be accessed",
			"check HOME or XDG_DATA_HOME permissions and try again",
		},
		"%s%w", lead, err,
	)
}

// handleDestinations implements REPL `/destinations [list | revoke <id> | clear]`.
// Revoking or clearing immediately invalidates live session destination
// authority so the next goal forces fresh consent.
func handleDestinations(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	store, err := sess.openTOFUStore()
	if err != nil {
		_, _ = fmt.Fprintln(out, "destinations failed: "+describeFailure(err).line("the saved destination trust store could not be opened"))
		return
	}
	switch {
	case len(fields) == 1 || (len(fields) == 2 && fields[1] == "list"):
		records, err := store.List(ctx)
		if err != nil {
			_, _ = fmt.Fprintln(out, "destinations failed: "+describeFailure(err).line("the saved destination trust store could not be read"))
			return
		}
		writeSavedDestinations(out, records)
		if sess != nil && sess.tofuSuppressed != nil && sess.tofuSuppressed.Load() {
			_, _ = fmt.Fprintln(out, "note: remembered destinations are suppressed for the rest of this session (cleared by /grants clear)")
		}
	case len(fields) == 3 && fields[1] == "revoke":
		id := fields[2]
		if !isValidDestTrustID(id) {
			_, _ = fmt.Fprintln(out, "destinations revoke failed: invalid destination id (expected 16 lowercase hex characters)")
			return
		}
		removed, found, err := store.Revoke(ctx, id)
		// Invalidate live authority even if the post-publication directory sync
		// returned errDestTrustDurability, since the record is already gone.
		revokedLive := found && sess.invalidateLiveDestination(removed)
		if err != nil && !found {
			_, _ = fmt.Fprintln(out, "destinations revoke failed: "+describeFailure(err).line("the saved destination trust store could not be updated"))
			return
		}
		if !found {
			_, _ = fmt.Fprintln(out, "saved destination not found")
			return
		}
		if revokedLive {
			_, _ = fmt.Fprintf(out, "revoked saved destination %s (%s %s); live session authority invalidated\n",
				removed.ID, destinationName(removed.Provider), formatRecordBaseURL(removed))
		} else {
			_, _ = fmt.Fprintf(out, "revoked saved destination %s (%s %s)\n",
				removed.ID, destinationName(removed.Provider), formatRecordBaseURL(removed))
		}
		writeUnconfirmedDestinationUpdate(out, err)
	case len(fields) == 2 && fields[1] == "clear":
		count, cleared, err := store.Clear(ctx)
		if cleared {
			// Invalidate live authority even if post-unlink directory sync
			// returned errDestTrustDurability, since records are already gone.
			sess.invalidateAllLiveDestinations()
		}
		if err != nil && !cleared {
			_, _ = fmt.Fprintln(out, "destinations clear failed: "+describeFailure(err).line("the saved destination trust store could not be cleared"))
			return
		}
		revokedLive := false
		if !cleared {
			revokedLive = sess.invalidateAllLiveDestinations()
		} else {
			revokedLive = sess != nil && sess.destAdmission != nil
		}
		switch {
		case !cleared && !revokedLive:
			_, _ = fmt.Fprintln(out, "saved destinations: none")
		case !cleared && revokedLive:
			_, _ = fmt.Fprintln(out, "saved destinations: none (live destination authority invalidated)")
		case count > 0 && revokedLive:
			_, _ = fmt.Fprintf(out, "saved destinations cleared (%d removed; live session authority invalidated)\n", count)
		case count > 0:
			_, _ = fmt.Fprintf(out, "saved destinations cleared (%d removed)\n", count)
		case revokedLive:
			_, _ = fmt.Fprintln(out, "saved destinations cleared (live session authority invalidated)")
		default:
			_, _ = fmt.Fprintln(out, "saved destinations cleared")
		}
		writeUnconfirmedDestinationUpdate(out, err)
	default:
		_, _ = fmt.Fprintln(out, destinationsSlashUsage)
	}
}

// writeUnconfirmedDestinationUpdate reports the error of an update that took
// effect: the records are gone, but a crash could still bring them back.
func writeUnconfirmedDestinationUpdate(out io.Writer, err error) {
	if err != nil {
		_, _ = fmt.Fprintln(out, "warning: "+describeFailure(err).line("the saved destination trust update could not be confirmed"))
	}
}

func (s *replSession) openTOFUStore() (*destinationTrustStore, error) {
	if s != nil && s.tofuStore != nil {
		return s.tofuStore, nil
	}
	var root string
	if s != nil {
		root = s.root
	}
	return newDestinationTrustStore(s.env(), root)
}

func (s *replSession) suppressTOFU() {
	if s == nil {
		return
	}
	if s.tofuSuppressed != nil {
		s.tofuSuppressed.Store(true)
	}
	if s.destAdmission != nil {
		s.destAdmission.suppressTOFU()
	}
}

// invalidateLiveDestination removes any active session authority matching the
// revoked persistent TOFU record so the next goal requires fresh consent.
func (s *replSession) invalidateLiveDestination(rec destinationTrustRecord) bool {
	if s == nil {
		return false
	}
	d, ok := rec.destination()
	if !ok {
		return false
	}
	revoked := false
	for k := range s.sessionRemoteGrants {
		if k.destination == d {
			delete(s.sessionRemoteGrants, k)
			revoked = true
		}
	}
	if s.destAdmission != nil && s.destAdmission.revokeDestination(d) {
		revoked = true
	}
	return revoked
}

// invalidateAllLiveDestinations revokes all live remote destination authority
// in the session when the operator runs /destinations clear.
func (s *replSession) invalidateAllLiveDestinations() bool {
	if s == nil {
		return false
	}
	revoked := len(s.sessionRemoteGrants) > 0
	s.sessionRemoteGrants = nil
	if s.destAdmission != nil {
		s.destAdmission.revokeWithNote(destinationsClearedNote)
		revoked = true
	}
	return revoked
}

func writeSavedDestinations(out io.Writer, records []destinationTrustRecord) {
	_, _ = fmt.Fprintln(out, "saved destinations:")
	if len(records) == 0 {
		_, _ = fmt.Fprintln(out, "  (none)")
		return
	}
	for _, r := range records {
		cred := "keyless"
		switch r.CredentialKind {
		case "env_ref":
			if len(r.APIKeyRefNames) > 0 {
				cred = "$" + strings.Join(r.APIKeyRefNames, ", $")
			}
		case "credential_store":
			cred = "OS credential store"
		}
		origin := destinationTrustOrigin{Kind: r.OriginKind, ID: r.OriginID}.display()
		purposes := make([]string, len(r.Purposes))
		for i, p := range r.Purposes {
			label, _ := purposeLabel(p)
			purposes[i] = label
		}
		line := fmt.Sprintf("  %s  %s  %s  (%s, %s, %s, uses: %s)",
			r.ID,
			destinationName(r.Provider),
			formatRecordBaseURL(r),
			r.APIFormat,
			cred,
			origin,
			strings.Join(purposes, ", "),
		)
		if r.SchemeVersion != provider.DestinationSchemeVersion {
			line += " [stale scheme]"
		}
		_, _ = fmt.Fprintln(out, line)
	}
}

func formatRecordBaseURL(r destinationTrustRecord) string {
	if d, ok := r.destination(); ok {
		return destinationURL(d)
	}
	return displayField(r.BaseURL)
}
