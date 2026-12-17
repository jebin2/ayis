package config

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Has reports whether a setting is mentioned at all - in the environment or in
// the file - even if it is empty. An empty GAME_NTFY_URL= is a choice to go
// without, which is not the same as never having been asked.
func (e *Env) Has(key string) bool {
	if _, ok := e.getenv(key); ok {
		return true
	}
	_, ok := e.vars[key]
	return ok
}

// Set writes one line in the settings file, replacing any earlier one and
// keeping every other line. The file is made readable by you alone before
// anything is written to it, and the write is atomic: a crash leaves the old
// file, not half of a new one. The in-memory view follows.
//
// A secret goes to the OS store when there is one, and .env holds "@keychain";
// a store that refuses it leaves it in .env, as before there was a store.
func (e *Env) Set(key, value string) error {
	wasVault := e.rawFileValue(key) == InVault
	stored, verr := e.keep(key, value)
	if verr != nil && wasVault && value != "" {
		// Never silently downgrade a secret already stored in the OS keychain into
		// plaintext .env when the keychain is locked or refusing writes.
		return verr
	}
	if err := rewrite(e.File, key, &stored); err != nil {
		return err
	}
	e.vars[key] = value
	return nil
}

// Unset takes one key out, keeping every other line.
func (e *Env) Unset(key string) error {
	if e.vault != nil && Secrets[key] {
		_ = e.vault.Delete(key)
	}
	if err := rewrite(e.File, key, nil); err != nil {
		return err
	}
	delete(e.vars, key)
	return nil
}

func rewrite(path, key string, value *string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var keep []string
	f, err := os.Open(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			if !strings.HasPrefix(sc.Text(), key+"=") {
				keep = append(keep, sc.Text())
			}
		}
		serr := sc.Err()
		_ = f.Close()
		if serr != nil {
			return serr
		}
	}
	if value != nil {
		keep = append(keep, key+"="+*value)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".env-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if len(keep) > 0 {
		if _, err := tmp.WriteString(strings.Join(keep, "\n") + "\n"); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// FileValue is a setting as the settings FILE has it, whatever the environment
// says: whether this computer was ever set up for something is a fact about the
// file, not about a variable that happens to be exported.
//
// A secret kept in the OS store is read back from it: callers compare values,
// and "@keychain" is not one.
func (e *Env) FileValue(key string) string {
	v := e.rawFileValue(key)
	if v == InVault {
		if e.vault == nil {
			return ""
		}
		if s, err := e.vault.Get(key); err == nil {
			return s
		}
		return ""
	}
	return v
}

// rawFileValue is the line as written, "@keychain" included.
func (e *Env) rawFileValue(key string) string {
	f, err := os.Open(e.File)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	val := ""
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), key+"="); ok {
			val = v
		}
	}
	return val
}
