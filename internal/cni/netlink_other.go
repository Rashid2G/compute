//go:build !linux

package cni

type defaultNetlinkClient struct{}

func (defaultNetlinkClient) EnsureBridge(uint32, string, int) (string, error) {
	return "", ErrUnsupportedPlatform
}

func (defaultNetlinkClient) DeleteBridge(uint32) error {
	return ErrUnsupportedPlatform
}

func (defaultNetlinkClient) EnsureTAP(string, string, int) (string, error) {
	return "", ErrUnsupportedPlatform
}

func (defaultNetlinkClient) EnsureVethPair(string, string, int, string, string, string, int) (string, error) {
	return "", ErrUnsupportedPlatform
}

func (defaultNetlinkClient) DeleteInterface(string) error {
	return ErrUnsupportedPlatform
}

func (defaultNetlinkClient) ListComputeInterfaces() ([]string, error) {
	return nil, ErrUnsupportedPlatform
}
