package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/docker/cli/cli/context/store"
)

// Read only the active context. The rest of config.json may include
// credentials and settings from Docker CLI plugins unknown to timmy.
func dockerSelection(data []byte) (map[string]json.RawMessage, string, error) {
	fields := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) != 0 {
		if err := json.Unmarshal(data, &fields); err != nil {
			return nil, "", err
		}
		if fields == nil {
			return nil, "", errors.New("expected a Docker config object")
		}
	}
	var name string
	if value := fields["currentContext"]; value != nil {
		if err := json.Unmarshal(value, &name); err != nil {
			return nil, "", err
		}
	}
	return fields, name, nil
}

// selectDockerContext reuses a context for this endpoint or creates one
// for this daemon. The login lock also protects timmy's other edits to
// config.json. Docker clients can change it throughout the daemon's life.
func selectDockerContext(ctx context.Context, dir, host string) (string, func() error, error) {
	lock, err := lockLogins(ctx, dir)
	if err != nil {
		return "", nil, err
	}
	defer lock.Close()
	path := filepath.Join(dir, "config.json")
	original, err := readClientConfig(path)
	if err != nil {
		return "", nil, err
	}
	fields, previous, err := dockerSelection(original)
	if err != nil {
		return "", nil, fmt.Errorf("read %s: %w", path, err)
	}
	previousValue := fields["currentContext"]
	contexts := store.New(filepath.Join(dir, "contexts"), store.NewConfig(nil))
	var inherited any
	if previous != "" && previous != "default" {
		if meta, e := contexts.GetMetadata(previous); e == nil {
			settings, _ := meta.Metadata.(map[string]any)
			inherited = settings[contextHistoryKey]
		} else if !errors.Is(e, os.ErrNotExist) {
			return "", nil, e
		}
	}
	history := contextHistory(previous, inherited)
	name, created, err := provisionDockerContext(contexts, host, history)
	if err != nil {
		return "", nil, err
	}
	installed := original
	if previous != name {
		fields["currentContext"], _ = json.Marshal(name)
		installed, err = json.MarshalIndent(fields, "", "  ")
		if err == nil {
			err = replaceClientConfig(path, installed)
		}
		if err != nil {
			if created != nil {
				contexts.Remove(name)
			}
			return "", nil, err
		}
	}
	restore := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lock, err := lockLogins(ctx, dir)
		if err != nil {
			return err
		}
		defer lock.Close()
		remove := false
		if created != nil {
			meta, err := contexts.GetMetadata(name)
			switch {
			case errors.Is(err, os.ErrNotExist):
				// The selection can still point to the removed context.
			case err != nil:
				return err
			default:
				tls, err := contexts.ListTLSFiles(name)
				if err != nil {
					return err
				}
				if !reflect.DeepEqual(meta, *created) || len(tls) != 0 {
					return nil // The user changed or replaced this context.
				}
				remove = true
			}
		}
		current, err := readClientConfig(path)
		if err != nil {
			return err
		}
		fields, selected, err := dockerSelection(current)
		if err != nil {
			return err
		}
		if selected == name && previous != name {
			prior, err := survivingDockerContext(contexts, history)
			if err != nil {
				return err
			}
			data := original
			if !bytes.Equal(current, installed) || prior != previous {
				delete(fields, "currentContext")
				if prior == previous && previousValue != nil {
					fields["currentContext"] = previousValue
				} else if prior != "" {
					fields["currentContext"], _ = json.Marshal(prior)
				}
				data, err = json.MarshalIndent(fields, "", "  ")
				if err != nil {
					return err
				}
			}
			if err := replaceClientConfig(path, data); err != nil {
				return err
			}
		}
		if remove {
			return contexts.Remove(name)
		}
		return nil
	}
	return name, restore, nil
}

func survivingDockerContext(s *store.ContextStore, history []any) (string, error) {
	for _, value := range history {
		name := value.(string)
		if name == "default" {
			return name, nil
		}
		if _, err := s.GetMetadata(name); err == nil {
			return name, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

func provisionDockerContext(contexts *store.ContextStore, host string, history []any) (string, *store.Metadata, error) {
	name := "timmy"
	for {
		existing, err := contexts.GetMetadata(name)
		if err == nil {
			endpoint, _ := existing.Endpoints["docker"].(map[string]any)
			tls, err := contexts.ListTLSFiles(name)
			if err != nil {
				return "", nil, err
			}
			if endpoint["Host"] == host && len(tls) == 0 {
				return name, nil, nil
			}
		} else if errors.Is(err, os.ErrNotExist) {
			// Reserve the name before CreateOrUpdate, which could otherwise
			// overwrite a context created between lookup and write.
			info := contexts.GetStorageInfo(name)
			if _, err := os.Stat(info.TLSPath); err == nil {
				name = "timmy-" + randomID()[:8]
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", nil, err
			}
			if err := os.MkdirAll(filepath.Dir(info.MetadataPath), 0700); err != nil {
				return "", nil, err
			}
			if err := os.Mkdir(info.MetadataPath, 0700); err == nil {
				settings := map[string]any{"Description": "Timmy daemon", "timmy-session": randomID()}
				if len(history) != 0 {
					settings[contextHistoryKey] = history
				}
				meta := store.Metadata{Name: name, Metadata: settings,
					Endpoints: map[string]any{"docker": map[string]any{"Host": host, "SkipTLSVerify": false}}}
				if err := contexts.CreateOrUpdate(meta); err != nil {
					os.Remove(info.MetadataPath)
					return "", nil, err
				}
				return name, &meta, nil
			} else if !errors.Is(err, os.ErrExist) {
				return "", nil, err
			}
		} else {
			return "", nil, err
		}
		name = "timmy-" + randomID()[:8]
	}
}
