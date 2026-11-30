package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
)

var errCacheInvalid = errors.New("invalid cache input")

var cacheGitHubPartPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

func canonicalCacheUUID(value string) bool {
	identity, err := uuid.Parse(value)
	return err == nil && identity != uuid.Nil && identity.String() == value
}

func validCacheGitHubPart(value string) bool {
	return value != "." && value != ".." && cacheGitHubPartPattern.MatchString(value)
}

// readCacheObject accepts one JSON object of at most 4 KiB holding exactly
// the given fields, each non-null.
func readCacheObject(encoded []byte, fields []string) error {
	if len(encoded) > 4096 || !utf8.Valid(encoded) {
		return errCacheInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	if first, err := decoder.Token(); err != nil || first != json.Delim('{') {
		return errCacheInvalid
	}
	seen := make(map[string]bool, len(fields))
	for _, field := range fields {
		seen[field] = false
	}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] {
			return errCacheInvalid
		}
		if _, allowed := seen[key]; !allowed {
			return errCacheInvalid
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil || bytes.Equal(value, []byte("null")) {
			return errCacheInvalid
		}
	}
	if _, err := decoder.Token(); err != nil {
		return errCacheInvalid
	}
	for _, present := range seen {
		if !present {
			return errCacheInvalid
		}
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errCacheInvalid
	}
	return nil
}

func cacheGitHubClient(scopeURL, path string, options ...scaleset.HTTPOption) (*scaleset.Client, error) {
	encoded, err := readProtectedCacheFile(path, true)
	if err != nil || len(encoded) > 4096 {
		return nil, errors.New("protected GitHub credential unavailable")
	}
	token := strings.TrimSpace(string(encoded))
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("invalid protected GitHub credential")
	}
	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{GitHubConfigURL: scopeURL, PersonalAccessToken: token}, options...)
}

// readProtectedCacheFile reads a root-owned, single-link regular file that is
// not group or world writable (nor readable at all when private).
func readProtectedCacheFile(path string, private bool) ([]byte, error) {
	return readProtectedCacheFileLimit(path, private, 4096)
}

func readProtectedCacheFileLimit(path string, private bool, limit int64) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errCacheInvalid
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errCacheInvalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || private && info.Mode().Perm()&0077 != 0 {
		return nil, errCacheInvalid
	}
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !ok || metadata.Uid != 0 || metadata.Nlink != 1 {
		return nil, errCacheInvalid
	}
	return io.ReadAll(io.LimitReader(file, limit+1))
}

// readOwnedPrivateFile reads a credential the way readProtectedCacheFile does,
// for processes that may run as an operator account rather than root: the
// final path component must not be a symlink, and the opened file must be a
// single-link regular file owned by this process's effective user with no
// group or world permissions. Checks apply to the opened descriptor, so a swap
// after them cannot substitute another file.
func readOwnedPrivateFile(path string, limit int64) ([]byte, error) {
	data, err := readOwnedFile(path, true, limit)
	if err != nil {
		return nil, errCacheInvalid
	}
	return data, nil
}

// readOwnedFile is readOwnedPrivateFile that also admits group/world-readable
// (never writable) files when private is false, and reports a missing file as
// os.ErrNotExist so callers can tell absence from refusal.
func readOwnedFile(path string, private bool, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, errCacheInvalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, errCacheInvalid
	}
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || private && info.Mode().Perm()&0077 != 0 ||
		!ok || int(metadata.Uid) != os.Geteuid() || metadata.Nlink != 1 || info.Size() > limit {
		return nil, errCacheInvalid
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errCacheInvalid
	}
	return data, nil
}

// readTrustedConfigFile reads configuration that names commands this process
// will run: it must be a regular file (not a symlink) that only this user or
// root could have written. Readable modes stay allowed; config is not secret.
func readTrustedConfigFile(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || !ok ||
		int(metadata.Uid) != os.Geteuid() && metadata.Uid != 0 || info.Size() > limit {
		return nil, errCacheInvalid
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errCacheInvalid
	}
	return data, nil
}

// writePrivateFileAtomic publishes data at path as a fresh 0600 file: an
// exclusive temporary in the same directory, synced, renamed over path (which
// replaces a symlink rather than writing through it), then the directory is
// synced so the rename survives a crash.
func writePrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// cacheSocketDirectoryGroup admits only the jailed Firecracker's group (mode
// 3770). Firecracker must create its own v.sock beside cache-host's sockets;
// setgid gives new sockets that group without CAP_CHOWN, and the sticky bit
// stops Firecracker removing or replacing cache-host's root-owned sockets.
func cacheSocketDirectoryGroup(dir string) (uint32, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0770 || info.Mode()&(os.ModeSetgid|os.ModeSticky) != os.ModeSetgid|os.ModeSticky || info.Mode()&os.ModeSetuid != 0 {
		return 0, errCacheInvalid
	}
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !ok || metadata.Uid != 0 {
		return 0, errCacheInvalid
	}
	return metadata.Gid, nil
}
