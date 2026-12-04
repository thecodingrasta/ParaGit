package fsops

import (
	"fmt"
	"os"
	"path"

	"paragit/internal/model"
)

const TempPrefix = ".paragit-tmp-"

const writeStaging = ".paragit/staging"

func WriteStagingDirectory(token string) string { return path.Join(writeStaging, token) }

func (r *Root) StartWriteStaging(token string) error {
	if !model.ValidID(token) {
		return fmt.Errorf("invalid write staging token")
	}
	return r.MkdirAll(WriteStagingDirectory(token), 0700)
}

func (r *Root) FinishWriteStaging(token string) error {
	if !model.ValidID(token) {
		return fmt.Errorf("invalid write staging token")
	}
	err := r.Remove(WriteStagingDirectory(token))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// OwnedWritePath stays inside ParaGit metadata. A source file using a
// prior temporary name is outside the cleanup boundary.
func OwnedWritePath(token, destination string) string {
	if token == "" {
		return ""
	}
	return path.Join(WriteStagingDirectory(token), model.Hash([]byte(destination))[:32])
}

func (r *Root) atomicTemp(name, temporary string) (string, error) {
	if temporary != "" {
		if err := r.guard(temporary, true); err != nil {
			return "", err
		}
		if temporary == name {
			return "", fmt.Errorf("atomic temporary path equals its destination")
		}
		return temporary, nil
	}
	id, err := model.ID()
	if err != nil {
		return "", err
	}
	return path.Join(path.Dir(name), TempPrefix+id), nil
}
