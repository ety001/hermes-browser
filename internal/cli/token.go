// Local lease token files: ~/.hermes-browser/lease/<holder>.token holds the
// lease_id a CLI acquire/adopt saved (§3.2), so later exec/release calls
// can renew and release the lease by token from any process. Permissions
// matter: the token authorizes foreground-input operations, so the file is
// 0600 and the directory 0700 — enforced on every write, not only hoped
// for from the umask at creation.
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

// saveLeaseToken writes the lease_id to the holder's token file: the
// directory ends up 0700 and the file 0600 whether they are created now
// or already existed (a pre-existing directory or file with wider
// permissions is tightened — the token authorizes foreground input). The
// write lands through a temporary file and a rename, so a concurrent
// reader — another exec of the same holder — sees either the old token
// or the new one, never a truncated file.
func saveLeaseToken(holder, leaseID string) (string, error) {
	dir, err := leaseTokenDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating lease token directory: %w", err)
	}
	if err := tighten(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, holder+".token")

	// os.CreateTemp creates with 0600 regardless of the umask.
	tmp, err := os.CreateTemp(dir, "."+holder+".-*.tmp")
	if err != nil {
		return "", fmt.Errorf("writing lease token file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(leaseID); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", fmt.Errorf("writing lease token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("writing lease token file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("writing lease token file: %w", err)
	}
	return path, nil
}

// tighten makes sure path has exactly the permission bits want, and
// changes them when it does not (a directory that predates this code, a
// umask that added bits at creation, a manual chmod).
func tighten(path string, want os.FileMode) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("checking permissions of %s: %w", path, err)
	}
	if fi.Mode().Perm() == want {
		return nil
	}
	if err := os.Chmod(path, want); err != nil {
		return fmt.Errorf("setting %s to %o: %w", path, want, err)
	}
	return nil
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
