package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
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
