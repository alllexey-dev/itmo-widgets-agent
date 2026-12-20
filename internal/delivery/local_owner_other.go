//go:build !unix

package delivery

import "github.com/alllexey-dev/itmo-widgets-agent/internal/state"

// The pilot requires Unix directory and file permissions and directory sync.
func loginFiles(state.Files) loginStorage { return nil }
