package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Deploy outcomes recorded in v1Service.LastResult (the v1 state format the
// deploy code still writes until it moves onto the engine).
const (
	resultHealthy         = "healthy"
	resultRolledBack      = "failed, rolled back"
	resultRollbackFailed  = "failed, rollback failed"
	resultNoRollback      = "failed, no previous release to roll back to"
	resultUntouched       = "failed to pull, nothing changed"
	resultPreDeployFailed = "pre_deploy failed, nothing changed"
	resultPreSwapFailed   = "pre_swap failed, nothing changed"
	resultReceiveFailed   = "artifacts not received, nothing changed"
	resultPreflightFailed = "preflight failed, nothing changed"
	resultInstallFailed   = "install failed, nothing changed"
)

// composeCurrent is the hash of the compose file in use ("" for the
// configured one).
func (s *v1State) composeCurrent() string {
	if s.Compose == nil {
		return ""
	}
	return s.Compose.Current
}

func composeDir(stateDir, project string) string {
	return filepath.Join(stateDir, project+".compose")
}

func composePath(stateDir, project, hash string) string {
	return filepath.Join(composeDir(stateDir, project), hash+".yml")
}

// storeCompose saves a compose file sent with a deploy under its content
// hash and returns the hash. Storing the same file twice is a no-op.
func storeCompose(stateDir, project string, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	dir := composeDir(stateDir, project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := composePath(stateDir, project, hash)
	if _, err := os.Stat(path); err == nil {
		return hash, nil
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return hash, os.Rename(tmp.Name(), path)
}

// pruneCompose deletes stored compose files other than the current and
// previous ones: nothing can roll back further than that.
func (s *v1State) pruneCompose(stateDir, project string) error {
	entries, err := os.ReadDir(composeDir(stateDir, project))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	if s.Compose != nil {
		keep[s.Compose.Current+".yml"] = true
		keep[s.Compose.Previous+".yml"] = true
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			if err := os.Remove(filepath.Join(composeDir(stateDir, project), e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// loadV1State reads a project's state. A project that has never been
// deployed has empty state, not an error.
func loadV1State(stateDir, project string) (*v1State, error) {
	st := &v1State{Services: map[string]*v1Service{}}
	data, err := os.ReadFile(statePath(stateDir, project))
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("corrupt state file %s: %w", statePath(stateDir, project), err)
	}
	if st.Services == nil {
		st.Services = map[string]*v1Service{}
	}
	return st, nil
}

// service returns the state for a service, creating it if needed.
func (s *v1State) service(svc *Service) *v1Service {
	ss := s.Services[svc.Name]
	if ss == nil {
		ss = &v1Service{}
		s.Services[svc.Name] = ss
	}
	ss.Repository = svc.Repository
	return ss
}

// save writes the state atomically (temp file + rename), so a crash
// mid-write can't leave the rollback target unreadable.
func (s *v1State) save(stateDir, project string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, project+".json.tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), statePath(stateDir, project))
}
