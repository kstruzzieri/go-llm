package mcpclient

import (
	"errors"
	"testing"
)

func TestFirstPinNoticeText(t *testing.T) {
	var err error = &FirstPinNotice{Alias: "srv", Digest: "abc", Tools: []string{"srv_a", "srv_b"}}
	var got *FirstPinNotice
	if !errors.As(err, &got) || got.Alias != "srv" {
		t.Fatal("errors.As failed")
	}
	want := `server "srv": first pin abc; connection pinned; tools: srv_a, srv_b; use explicit alias= values for stable pins`
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
}

func TestTruncationNoticeText(t *testing.T) {
	var err error = &TruncationNotice{Alias: "srv", Tool: "t", Bytes: 4096}
	var got *TruncationNotice
	if !errors.As(err, &got) || got.Bytes != 4096 {
		t.Fatal("errors.As failed")
	}
	want := `server "srv": tool "t" description truncated to 4096 bytes`
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
}
