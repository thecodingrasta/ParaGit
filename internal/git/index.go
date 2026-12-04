package git

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
)

func (r *Repository) RunIndex(ctx context.Context, directory, index string, input []byte, args ...string) ([]byte, error) {
	if !filepath.IsAbs(index) {
		return nil, fmt.Errorf("alternate index must be absolute")
	}
	command := r.Command(ctx, directory, args...)
	command.Env = append(command.Env, "GIT_INDEX_FILE="+index)
	command.Stdin = bytes.NewReader(input)
	return runCaptured(ctx, command, "git "+args[0]+" with isolated index")
}
