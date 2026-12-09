package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// A second foreground run can outlive the run that selected its previous
// context. Keep the preceding names in the temporary context itself so
// that either shutdown order can return to the original selection.
const contextHistoryKey = "timmy-previous-contexts"

func contextHistory(previous string, inherited any) []any {
	if previous == "" {
		return nil
	}
	names := []any{previous}
	prior, _ := inherited.([]any)
	for _, value := range prior {
		if name, ok := value.(string); ok && name != "" {
			names = append(names, name)
		}
	}
	return names
}

// readClientConfig distinguishes an absent config from an existing empty one.
func readClientConfig(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// replaceClientConfig follows the user's symlink and publishes the new
// bytes atomically. A nil original means the temporary file can go away.
func replaceClientConfig(path string, data []byte) error {
	target, err := filepath.EvalSymlinks(path)
	if err == nil {
		path = target
	} else if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		return err
	}
	if data == nil {
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeAtomic(path, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}
