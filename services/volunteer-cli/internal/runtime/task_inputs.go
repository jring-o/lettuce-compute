package runtime

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// Keep task inputs on the measured volume while preparing shared files.
// A refusal must leave previous inputs, checkpoints, and resumable downloads
// alone. Only expose the new files at their final paths after preparation.
type taskInputs struct {
	dir, dest  string
	names      []string
	keepBackup bool
}

func stageTaskInputs(dest string, wu *WorkUnit) (*taskInputs, error) {
	s := &taskInputs{dir: dest, dest: dest}
	if len(wu.ExecutionSpec.SharedArtifacts) == 0 || (len(wu.InputData) == 0 && wu.InputDataURL == "" && wu.ParametersJSON == "") {
		return s, nil
	}
	dir, err := os.MkdirTemp(dest, ".inputs-")
	if err != nil {
		return nil, fmt.Errorf("stage task inputs: %w", err)
	}
	s.dir = dir
	return s, nil
}

func (s *taskInputs) path(name string) string {
	if s.dir != s.dest {
		s.names = append(s.names, name)
	}
	return filepath.Join(s.dir, name)
}

func (s *taskInputs) install() (err error) {
	// Keep prior files in the staging directory until every new file is in
	// place. Reverse both the backups and the installs if a later move fails.
	type move struct{ from, to string }
	var done []move
	rename := func(from, to string) error {
		if e := os.Rename(from, to); e != nil {
			return e
		}
		done = append(done, move{from, to})
		return nil
	}
	defer func() {
		if err == nil {
			return
		}
		for i := len(done) - 1; i >= 0; i-- {
			m := done[i]
			if e := os.Rename(m.to, m.from); e != nil {
				// Never discard the only surviving copy during cleanup.
				s.keepBackup = true
				err = errors.Join(err, fmt.Errorf("restore task input: %w", e))
			}
		}
	}()
	for _, name := range s.names {
		target := filepath.Join(s.dest, name)
		if info, e := os.Lstat(target); e == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("install %s: expected a regular file", name)
			}
			if e := rename(target, filepath.Join(s.dir, ".old-"+name)); e != nil {
				return fmt.Errorf("back up %s: %w", name, e)
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		if err := rename(filepath.Join(s.dir, name), target); err != nil {
			return fmt.Errorf("install %s: %w", name, err)
		}
	}
	return nil
}

func (s *taskInputs) cleanup(logger *slog.Logger) {
	if s.dir != s.dest && !s.keepBackup {
		if err := os.RemoveAll(s.dir); err != nil {
			logger.Warn("remove staged task inputs", "error", err)
		}
	}
}
