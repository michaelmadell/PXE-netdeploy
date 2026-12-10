//go:build !windows && !linux

package smbhost

import "context"

// Probe reports unsupported host share auto-creation on non-Windows/Linux OSes.
func Probe(dataDir string) Capabilities {
	return Capabilities{
		CanAutoCreate:    false,
		AutoCreateReason: "Automatic SMB share creation is only supported on Windows hosts.",
		HostAddresses:    enumerateIPv4Addresses(),
	}
}

// AutoCreate is not supported on this host.
func AutoCreate(ctx context.Context, req CreateRequest) (CreateResult, error) {
	return CreateResult{}, ErrUnsupportedHost
}

// CreateLinuxSamba is not supported on this host.
func CreateLinuxSamba(ctx context.Context, req LinuxCreateRequest) (CreateResult, error) {
	return CreateResult{}, ErrUnsupportedHost
}

// PreserveDataDirOwnership is a no-op on this platform.
func PreserveDataDirOwnership(dataDir string) error {
	return nil
}
