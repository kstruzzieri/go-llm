package configproj

import (
	"cmp"
	"errors"
	"slices"

	"github.com/kstruzzieri/go-llm/consult"
)

const (
	defaultConsultTimeoutSeconds = 120
	defaultConsultMaxOutputBytes = 1 << 20
)

func loadConsultStatus(explicitPath string, skip bool) ConsultStatus {
	out := ConsultStatus{
		Status:      ConsultStatusDisabled,
		Consultants: []ConsultantView{},
	}
	if skip {
		return out
	}

	consultants, err := consult.Load(explicitPath)
	if err != nil {
		if errors.Is(err, consult.ErrDisabled) {
			return out
		}
		out.Status = ConsultStatusError
		var ce *consult.ConfigError
		if errors.As(err, &ce) {
			out.Diagnostic = &ConsultDiagnostic{
				ConsultantIndex: ce.Consultant,
				Rule:            ce.Rule,
			}
			return out
		}
		out.Diagnostic = &ConsultDiagnostic{
			ConsultantIndex: -1,
			Rule:            "consultants_unreadable",
		}
		return out
	}

	out.Status = ConsultStatusOK
	out.Consultants = make([]ConsultantView, 0, len(consultants))
	for _, c := range consultants {
		out.Consultants = append(out.Consultants, projectConsultant(c))
	}
	slices.SortFunc(out.Consultants, func(a, b ConsultantView) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// projectConsultant omits Command executable path, SHA256 digest, and argv,
// projecting only safe status metadata.
func projectConsultant(c consult.Consultant) ConsultantView {
	transport := c.Transport
	if transport == "" {
		transport = "exec"
	}
	timeout := c.TimeoutSeconds
	if timeout <= 0 {
		timeout = defaultConsultTimeoutSeconds
	}
	maxOut := c.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = defaultConsultMaxOutputBytes
	}
	return ConsultantView{
		Name:                    c.Name,
		Adapter:                 c.Adapter,
		Model:                   c.Model,
		Transport:               transport,
		TimeoutSeconds:          timeout,
		MaxOutputBytes:          maxOut,
		SHA256Pinned:            c.SHA256 != "",
		TrustedProcessEgress:    c.TrustedProcessEgress,
		TrustedVendorRuntime:    c.TrustedVendorRuntime,
		DisabledMCPServersCount: len(c.DisabledMCPServers),
	}
}
