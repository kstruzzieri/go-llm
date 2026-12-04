package mcpclient

import (
	"strings"
	"testing"
)

// TestAdmissionErrorText pins Error() for every refusal reason, so a change
// to how the review hint is chosen cannot move a byte of the text golem's -p
// line and the mcp_untrusted path print.
func TestAdmissionErrorText(t *testing.T) {
	const hint = "; review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=fs, then golem mcp approve with the -digest and -connection it prints"
	for _, tc := range []struct {
		name string
		err  *AdmissionError
		want string
	}{
		{"pin_missing", &AdmissionError{Alias: "fs", Reason: "pin_missing"}, `server "fs": pin_missing` + hint},
		{"connection_missing", &AdmissionError{Alias: "fs", Reason: "connection_missing"}, `server "fs": connection_missing` + hint},
		{"connection_changed", &AdmissionError{Alias: "fs", Reason: "connection_changed", ConnectionChanges: []string{"launcher", "argv"}},
			`server "fs": connection_changed; connection fields: launcher, argv` + hint},
		{"connection_mismatch", &AdmissionError{Alias: "fs", Reason: "connection_mismatch"}, `server "fs": connection_mismatch` + hint},
		{"catalog_changed", &AdmissionError{Alias: "fs", Reason: "catalog_changed", PinnedDigest: "sha256:p", CandidateDigest: "sha256:c",
			Diff: CatalogDiff{Added: []string{"mcp__fs__a"}, Changed: []CatalogChange{{Name: "mcp__fs__b", Fields: []string{"description"}}}}},
			`server "fs": catalog_changed; pinned sha256:p; candidate sha256:c; added: mcp__fs__a; changed: mcp__fs__b (description)` + hint},
		{"catalog_changed, no candidate", &AdmissionError{Alias: "fs", Reason: "catalog_changed"}, `server "fs": catalog_changed`},
		{"digest_mismatch", &AdmissionError{Alias: "fs", Reason: "digest_mismatch", CandidateDigest: "sha256:c"}, `server "fs": digest_mismatch; candidate sha256:c` + hint},
		{"selection_missing", &AdmissionError{Alias: "fs", Reason: "selection_missing", Names: []string{"read"}}, `server "fs": selection_missing: read`},
		{"env_unset", &AdmissionError{Alias: "fs", Reason: "env_unset", Names: []string{"A", "B"}}, `server "fs": env_unset: A, B`},
		{"pin_unavailable", &AdmissionError{Alias: "fs", Reason: "pin_unavailable"}, `server "fs": pin_unavailable`},
		{"unavailable", &AdmissionError{Alias: "fs", Reason: "unavailable"}, `server "fs": unavailable`},
		{"invalid_catalog", &AdmissionError{Alias: "fs", Reason: "invalid_catalog"}, `server "fs": invalid_catalog`},
		{"incomplete_catalog", &AdmissionError{Alias: "fs", Reason: "incomplete_catalog"}, `server "fs": incomplete_catalog`},
		{"invalid_config", &AdmissionError{Alias: "fs", Reason: "invalid_config"}, `server "fs": invalid_config`},
		{"launch_invalid", launchInvalid("fs", invalidIdentity, repairIdentity, nil), `server "fs": launch_invalid: ` + invalidIdentity},
		{"redirect_refused", &AdmissionError{Alias: "fs", Reason: "redirect_refused"}, `server "fs": redirect_refused`},
		{"destination_refused", &AdmissionError{Alias: "fs", Reason: "destination_refused"}, `server "fs": destination_refused`},
		{"pin_durability", &AdmissionError{Alias: "fs", Reason: "pin_durability"}, `server "fs": pin_durability; published bytes may already be present; durability is unconfirmed`},
		{"pin_conflict", &AdmissionError{Alias: "fs", Reason: "pin_conflict"}, `server "fs": pin_conflict`},
		{"pin_contention", &AdmissionError{Alias: "fs", Reason: "pin_contention"}, `server "fs": pin_contention`},
		{"canceled", &AdmissionError{Alias: "fs", Reason: "canceled"}, `server "fs": canceled`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.want {
				t.Errorf("Error() =\n%q\nwant\n%q", got, tc.want)
			}
			if got, want := tc.err.NeedsReview(), strings.HasSuffix(tc.want, hint); got != want {
				t.Errorf("NeedsReview() = %v, want %v (the hint's presence)", got, want)
			}
		})
	}
}
