package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/cli/cli/context/store"
)

func TestDockerContextRestore(t *testing.T) {
	for _, switched := range []bool{false, true} {
		dir := t.TempDir()
		contexts := store.New(filepath.Join(dir, "contexts"), store.NewConfig(nil))
		path := filepath.Join(dir, "config.json")
		if err := contexts.CreateOrUpdate(store.Metadata{Name: "work"}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"currentContext":"work","credsStore":"example"}`), 0600); err != nil {
			t.Fatal(err)
		}
		name, restore, err := selectDockerContext(t.Context(), dir, "tcp://127.0.0.1:1234")
		if err != nil || name != "timmy" {
			t.Fatalf("select: %q, %v", name, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fields, active, err := dockerSelection(data)
		if err != nil || active != name || string(fields["credsStore"]) != `"example"` {
			t.Fatalf("selected config: %s, %v", data, err)
		}
		if err := contexts.CreateOrUpdate(store.Metadata{Name: "later"}); err != nil {
			t.Fatal(err)
		}
		want := "work"
		if switched {
			fields["currentContext"] = json.RawMessage(`"later"`)
			want = "later"
		}
		fields["pluginOption"] = json.RawMessage(`{"enabled":true}`)
		data, _ = json.Marshal(fields)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := restore(); err != nil {
			t.Fatal(err)
		}
		data, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		fields, active, err = dockerSelection(data)
		if err != nil || active != want || fields["pluginOption"] == nil || string(fields["credsStore"]) != `"example"` {
			t.Fatalf("restored config: %s, %v", data, err)
		}
		if _, err := contexts.GetMetadata("later"); err != nil {
			t.Fatal(err)
		}
		if _, err := contexts.GetMetadata(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary Docker context: %v", err)
		}
	}
}

func TestDockerContextOwnership(t *testing.T) {
	dir := t.TempDir()
	contexts := store.New(filepath.Join(dir, "contexts"), store.NewConfig(nil))
	endpoint := "unix:///existing.sock"
	meta := store.Metadata{Name: "timmy", Endpoints: map[string]any{"docker": map[string]any{"Host": endpoint}}}
	if err := contexts.CreateOrUpdate(meta); err != nil {
		t.Fatal(err)
	}
	name, restore, err := selectDockerContext(t.Context(), dir, endpoint)
	if err != nil || name != meta.Name {
		t.Fatalf("reusing a matching endpoint: %s, %v", name, err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := contexts.GetMetadata(name); err != nil {
		t.Fatalf("pre-existing Docker context: %v", err)
	}
	name, restore, err = selectDockerContext(t.Context(), dir, "unix:///new.sock")
	if err != nil || name == meta.Name {
		t.Fatalf("context name collision: %s, %v", name, err)
	}
	// The user replaces the temporary context with one of their own at the
	// same name. Neither the selection nor the replacement belongs to us.
	meta.Name = name
	if err := contexts.CreateOrUpdate(meta); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, selected, err := dockerSelection(data); err != nil || selected != name {
		t.Fatalf("replaced context: %s, %v", selected, err)
	}
}

func TestDockerContextsStopOutOfOrder(t *testing.T) {
	dir := t.TempDir()
	contexts := store.New(filepath.Join(dir, "contexts"), store.NewConfig(nil))
	if err := contexts.CreateOrUpdate(store.Metadata{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"currentContext":"work"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, first, err := selectDockerContext(t.Context(), dir, "unix:///one")
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := selectDockerContext(t.Context(), dir, "unix:///two")
	if err != nil {
		t.Fatal(err)
	}
	if err := first(); err != nil {
		t.Fatal(err)
	}
	if err := second(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, selected, err := dockerSelection(data); err != nil || selected != "work" {
		t.Fatalf("after both daemons stopped: %s, %v", selected, err)
	}
}
