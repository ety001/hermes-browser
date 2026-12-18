// Local lease token files: ~/.hermes-browser/lease/<holder>.token holds the
// lease_id a CLI acquire/adopt saved (§3.2), so later exec/release calls
// can renew and release the lease by token from any process. Permissions
// matter: the token authorizes foreground-input operations, so the file is
// 0600 and the directory 0700.
package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// leaseTokenDir is the directory under the user's home holding the tokens.
func leaseTokenDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("getting home directory: %w", err)
	}
	return filepath.Join(home, ".hermes-browser", "lease"), nil
}

// leaseTokenPath is the token file path for holder (holder must already
// have passed validHolder — the regex guarantees no path separators).
func leaseTokenPath(holder string) (string, error) {
	dir, err := leaseTokenDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, holder+".token"), nil
}

// saveLeaseToken writes the lease_id to the holder's token file, creating
// the directory with 0700 and the file with 0600. An existing file keeps
// its (already 0600) permissions; the write truncates.
func saveLeaseToken(holder, leaseID string) (string, error) {
	dir, err := leaseTokenDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating lease token directory: %w", err)
	}
	path := filepath.Join(dir, holder+".token")
	if err := os.WriteFile(path, []byte(leaseID), 0o600); err != nil {
		return "", fmt.Errorf("writing lease token file: %w", err)
	}
	return path, nil
}

// loadLeaseToken reads the holder's saved lease_id. (false, nil) means
// there is no file — a normal state for exec, not an error.
func loadLeaseToken(holder string) (string, bool, error) {
	path, err := leaseTokenPath(holder)
	if err != nil {
		return "", false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading lease token file: %w", err)
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", false, fmt.Errorf("lease token file %s is empty", path)
	}
	return id, true, nil
}

// removeLeaseToken deletes the holder's token file, if any. A missing file
// is not an error.
func removeLeaseToken(holder string) error {
	path, err := leaseTokenPath(holder)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing lease token file: %w", err)
	}
	return nil
}
