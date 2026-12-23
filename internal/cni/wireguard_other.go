//go:build !linux

package cni

type unsupportedWireGuardBackend struct{}

func newPlatformWireGuardBackend() WireGuardBackend {
	return unsupportedWireGuardBackend{}
}

func (unsupportedWireGuardBackend) EnsureDevice(WireGuardConfig) error { return ErrUnsupportedPlatform }
func (unsupportedWireGuardBackend) UpsertPeer(string, WireGuardPeer) error {
	return ErrUnsupportedPlatform
}
func (unsupportedWireGuardBackend) RemovePeer(string, string) error   { return ErrUnsupportedPlatform }
func (unsupportedWireGuardBackend) ReplaceRoute(string, string) error { return ErrUnsupportedPlatform }
func (unsupportedWireGuardBackend) DeleteRoute(string, string) error  { return ErrUnsupportedPlatform }
func (unsupportedWireGuardBackend) DeleteDevice(string) error         { return ErrUnsupportedPlatform }
