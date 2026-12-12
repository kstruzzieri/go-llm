package provider

// FinishReason classifies why a model stopped generating an answer.
type FinishReason string

const (
	FinishStop          FinishReason = "stop"
	FinishLength        FinishReason = "length"
	FinishToolCalls     FinishReason = "tool_calls"
	FinishContentFilter FinishReason = "content_filter"
	FinishUnknown       FinishReason = "unknown"
)

// FinishInfo distinguishes an omitted reason from an unrecognized one.
// Both yield FinishUnknown, but only the latter sets Reported.
type FinishInfo struct {
	Reason   FinishReason
	Reported bool
}

// NormalizeFinishReason maps a backend reason to the response string.
// Keep an omitted reason empty so it stays absent on a JSON round trip.
func NormalizeFinishReason(raw string) string {
	switch FinishReason(raw) {
	case "", FinishStop, FinishLength, FinishToolCalls, FinishContentFilter:
		return raw
	default:
		return string(FinishUnknown)
	}
}

func finishInfo(raw string) FinishInfo {
	if raw == "" {
		return FinishInfo{Reason: FinishUnknown}
	}
	return FinishInfo{Reason: FinishReason(NormalizeFinishReason(raw)), Reported: true}
}

// Finish returns the reported chat finish reason without inferring one from usage.
func (r ChatResponse) Finish() FinishInfo { return finishInfo(r.FinishReason) }

// Finish returns the reported generation finish reason without inferring one from usage.
func (r GenerateResponse) Finish() FinishInfo { return finishInfo(r.FinishReason) }
