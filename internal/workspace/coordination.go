package workspace

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"paragit/internal/fsops"
	"paragit/internal/model"
	"paragit/internal/state"
)

const coordinationFile = ".paragit-registry/coordination"
const coordinationLockFile = ".paragit-registry/coordination.lock"

func coordinationRecord() string {
	return "paragit-root/1 " + runtime.GOOS + "\n"
}

func checkCoordination(root *fsops.Root) (bool, error) {
	body, err := root.ReadFileLimit(coordinationFile, 128)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read root coordination record: %w", err)
	}
	if string(body) != coordinationRecord() {
		return false, model.Fail(3, "incompatible-root-coordination",
			fmt.Sprintf("Root coordination record does not match %q. Use the compatible ParaGit runtime or a separate root. If initialization was interrupted, stop all clients and inspect the root before repairing its coordination record.",
				strings.TrimSpace(coordinationRecord())))
	}
	return true, nil
}

func ensureCoordination(root *fsops.Root) error {
	exists, err := checkCoordination(root)
	if err != nil || exists {
		return err
	}
	if err := root.MkdirAll(".paragit-registry", 0700); err != nil {
		return err
	}
	var lock *state.Lock
	for attempt := 0; attempt < 50; attempt++ {
		lock, err = state.Acquire(root, coordinationLockFile)
		if err == nil {
			break
		}
		var failure *model.Failure
		if !errors.As(err, &failure) || failure.Code != "workspace-busy" {
			return err
		}
		if exists, checkErr := checkCoordination(root); checkErr != nil || exists {
			return checkErr
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lock == nil {
		return err
	}
	defer lock.Close()
	if exists, checkErr := checkCoordination(root); checkErr != nil || exists {
		return checkErr
	}
	if err := root.WriteAtomic(coordinationFile, []byte(coordinationRecord()), 0600); err != nil {
		return fmt.Errorf("initialize root coordination record: %w", err)
	}
	return nil
}

func (e *Engine) checkMutationCoordination() error {
	root, err := fsops.OpenRoot(e.WorkRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	return ensureCoordination(root)
}
