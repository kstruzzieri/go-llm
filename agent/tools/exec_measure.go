package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const (
	// maxExecMeasureBytes is the 256 MiB ceiling on executable content hashing
	// for execution approval keys (ADR 0006 §1a). Files larger than this limit
	// fail measurement and emit an empty ApprovalKey instead of falling back to
	// a path-only key.
	maxExecMeasureBytes int64 = 256 << 20

	// execMeasureChunkBytes bounds each streaming read chunk so context
	// cancellation is checked promptly while keeping syscall overhead low.
	execMeasureChunkBytes = 256 * 1024
)

// UnmeasuredExecApprovalNotice is the one-line fixed operator notice printed
// before a [y/N] prompt when a command's executable could not be measured
// (execute-only binary, file over 256 MiB, non-regular or swapped file, or I/O
// error; ADR 0006 §1a). It never carries raw OS errors.
const UnmeasuredExecApprovalNotice = "executable could not be measured, so this command cannot be granted for the session"

var (
	errExecUnmeasurable        = errors.New("executable cannot be measured")
	errExecSwapped             = errors.New("executable changed during measurement")
	errExecIdentityUnavailable = errors.New("executable file identity unavailable")
	errExecTooLarge            = errors.New("executable exceeds measurement ceiling")
)

// execMeasurement captures the verified executable identity and content digest
// from one open descriptor (ADR 0006 §1a).
type execMeasurement struct {
	resolvedPath  string
	canonicalPath string
	hasIdentity   bool
	dev           uint64
	ino           uint64
	digest        string
}

func (m execMeasurement) equal(other execMeasurement) bool {
	if m.resolvedPath != other.resolvedPath ||
		m.canonicalPath != other.canonicalPath ||
		m.hasIdentity != other.hasIdentity ||
		m.digest != other.digest {
		return false
	}
	if m.hasIdentity && (m.dev != other.dev || m.ino != other.ino) {
		return false
	}
	return true
}

// measureExecutable measures the resolved executable at resolvedPath from one
// open descriptor under the 256 MiB ceiling (ADR 0006 §1a). On Unix the open
// uses O_NONBLOCK so a path swapped to a FIFO cannot stall preparation. Before
// reading any byte, the descriptor must be a regular file matching resolvedInfo
// via os.SameFile and matching the symlink-resolved canonical path.
func measureExecutable(ctx context.Context, resolvedPath string, resolvedInfo os.FileInfo) (execMeasurement, error) {
	return measureExecutableLimit(ctx, resolvedPath, resolvedInfo, maxExecMeasureBytes)
}

func measureExecutableLimit(ctx context.Context, resolvedPath string, resolvedInfo os.FileInfo, limit int64) (execMeasurement, error) {
	if err := ctx.Err(); err != nil {
		return execMeasurement{}, err
	}
	if resolvedPath == "" || resolvedInfo == nil || !resolvedInfo.Mode().IsRegular() || limit < 0 {
		return execMeasurement{}, errExecUnmeasurable
	}
	canonicalPath, err := filepath.EvalSymlinks(resolvedPath)
	if err != nil {
		return execMeasurement{}, err
	}
	canonicalPath = filepath.Clean(canonicalPath)

	f, err := os.OpenFile(resolvedPath, harnessOpenFlags, 0)
	if err != nil {
		return execMeasurement{}, err
	}
	defer func() { _ = f.Close() }()

	fdInfo, err := f.Stat()
	if err != nil {
		return execMeasurement{}, err
	}
	if !fdInfo.Mode().IsRegular() || !os.SameFile(fdInfo, resolvedInfo) {
		return execMeasurement{}, errExecSwapped
	}
	canonInfo, err := os.Stat(canonicalPath)
	if err != nil || !canonInfo.Mode().IsRegular() || !os.SameFile(canonInfo, fdInfo) {
		return execMeasurement{}, errExecSwapped
	}

	var dev, ino uint64
	if scratchIdentitySupported {
		dev, ino, _, _ = statIdentity(fdInfo)
		if ino == 0 {
			return execMeasurement{}, errExecIdentityUnavailable
		}
	}
	if fdInfo.Size() > limit {
		return execMeasurement{}, errExecTooLarge
	}

	h := sha256.New()
	buf := make([]byte, execMeasureChunkBytes)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return execMeasurement{}, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return execMeasurement{}, errExecTooLarge
			}
			_, _ = h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return execMeasurement{}, rerr
		}
	}

	return execMeasurement{
		resolvedPath:  resolvedPath,
		canonicalPath: canonicalPath,
		hasIdentity:   scratchIdentitySupported,
		dev:           dev,
		ino:           ino,
		digest:        hex.EncodeToString(h.Sum(nil)),
	}, nil
}
