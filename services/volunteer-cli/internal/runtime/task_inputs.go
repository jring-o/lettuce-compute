package runtime

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// Keep task inputs on the measured volume while preparing shared files.
// A refusal must leave previous inputs, checkpoints, and resumable downloads
// alone. Only expose the new files at their final paths after preparation.
type taskInputs struct {
	dir, dest string
	names     []string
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

func (s *taskInputs) install() error {
	for _, name := range s.names {
		if err := os.Rename(filepath.Join(s.dir, name), filepath.Join(s.dest, name)); err != nil {
			return fmt.Errorf("install %s: %w", name, err)
		}
	}
	return nil
}

func (s *taskInputs) cleanup(logger *slog.Logger) {
	if s.dir != s.dest {
		if err := os.RemoveAll(s.dir); err != nil {
			logger.Warn("remove staged task inputs", "error", err)
		}
	}
}
