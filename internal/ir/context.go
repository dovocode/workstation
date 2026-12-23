package ir

import (
	"os"
	"os/user"
	"runtime"
)

// DefaultArch returns the host CPU architecture matching Go's GOARCH ("arm64", "amd64", ...).
func DefaultArch() string {
	return runtime.GOARCH
}

// CurrentUsername returns the current OS user's login name, falling back to $USER.
func CurrentUsername() string {
	if u, err := user.Current(); err == nil && u != nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}
