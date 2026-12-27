//go:build unix && !linux && !darwin

package tools

type fdPeerIdentity struct{}

func snapshotFDPeer(int, uint32) (fdPeerIdentity, bool, bool) {
	return fdPeerIdentity{}, false, true
}

func sameOpenFileDescription(_ int, pinID openFDIdentity, hasPinID bool, fd int) bool {
	return hasPinID && matchesOpenFDIdentity(pinID, fd)
}
