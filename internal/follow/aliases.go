package follow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

var aliasPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,47}$`)

func validateAlias(alias string) error {
	if !aliasPattern.MatchString(alias) || idPattern.MatchString(alias) {
		return errors.New("alias must be 1–48 letters, digits, underscores or hyphens, start with a letter or digit, and not be a session ID")
	}
	return nil
}

func readAliases(root string) (map[string]string, error) {
	aliases := map[string]string{}
	err := readJSON(filepath.Join(root, "aliases.json"), &aliases)
	if errors.Is(err, os.ErrNotExist) {
		return aliases, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read aliases: %w", err)
	}
	seen := map[string]bool{}
	for alias, id := range aliases {
		if validateAlias(alias) != nil || !idPattern.MatchString(id) || seen[id] {
			return nil, errors.New("invalid alias registry")
		}
		seen[id] = true
	}
	if aliases == nil {
		return nil, errors.New("invalid alias registry")
	}
	return aliases, nil
}

func aliasFor(root, id string) (string, error) {
	aliases, err := readAliases(root)
	if err != nil {
		return "", err
	}
	for alias, target := range aliases {
		if target == id {
			return alias, nil
		}
	}
	return "", nil
}

// Registry writes are serialized across CLI processes; readers see one atomic
// snapshot. Mutable aliases never modify session identity or capture evidence.
func setAlias(root string, s Session, alias string, refresh bool) error {
	if alias != "" {
		if err := validateAlias(alias); err != nil {
			return err
		}
	}
	if err := privateDir(root); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(root, ".aliases.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	aliases, err := readAliases(root)
	if err != nil {
		return err
	}
	if owner, exists := aliases[alias]; alias != "" && exists && owner != s.ID {
		return fmt.Errorf("alias %q is already used by session %s", alias, owner)
	}
	for old, owner := range aliases {
		if owner == s.ID {
			delete(aliases, old)
		}
	}
	if alias != "" {
		aliases[alias] = s.ID
	}
	if err := atomicJSON(filepath.Join(root, "aliases.json"), aliases); err != nil {
		return err
	}
	if refresh {
		if _, err := os.Stat(filepath.Join(s.Runtime, "tmux.sock")); err == nil {
			scope := []string{"-g"}
			if !s.MultiShell {
				scope = []string{"-t", "follow"}
			}
			args := append([]string{"set-option"}, scope...)
			args = append(args, "status-right-length", "80", ";", "set-option")
			args = append(args, scope...)
			args = append(args, "status-right", sessionLabel(s.ID, alias))
			if _, err := tmux(s, args...); err != nil {
				return fmt.Errorf("alias saved, but terminal label could not be refreshed: %w", err)
			}
		}
	}
	return nil
}

func sessionLabel(id, alias string) string {
	if alias == "" {
		return id
	}
	return alias + " (" + id + ")"
}

func resolveSession(root, target string, inherit bool) (string, error) {
	if target == "" {
		if !inherit {
			return "", errors.New("provide a session ID or alias")
		}
		target = os.Getenv("FOLLOW_SESSION")
		if target == "" {
			return "", errors.New("no current Follow session; provide a session ID or alias")
		}
		if !idPattern.MatchString(target) {
			return "", errors.New("invalid FOLLOW_SESSION; provide an explicit session ID or alias")
		}
	}
	if idPattern.MatchString(target) {
		return sessionDir(root, target)
	}
	if err := validateAlias(target); err != nil {
		return "", err
	}
	aliases, err := readAliases(root)
	if err != nil {
		return "", err
	}
	id, ok := aliases[target]
	if !ok {
		return "", fmt.Errorf("unknown session alias %q", target)
	}
	return sessionDir(root, id)
}
