package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lettuce-compute/volunteer-cli/internal/config"
)

func twoOverrideHeads(t *testing.T, dir string) string {
	t.Helper()
	c := config.Defaults()
	c.DataDir = dir
	c.Servers = []config.ServerConfig{
		{Name: "alpha", GRPCAddress: "alpha.test:443", LeafPreferences: config.LeafPreferences{
			Weights: map[string]int{"simulation": 42, "weight-only": 19},
			Cores:   map[string]int{"simulation": 3}, MaxRunning: map[string]int{"simulation": 2},
		}},
		{Name: "beta", GRPCAddress: "beta.test:443", LeafPreferences: config.LeafPreferences{
			Weights: map[string]int{"study": 65}, Cores: map[string]int{"study": 4}, MaxRunning: map[string]int{"study": 1},
		}},
	}
	file := filepath.Join(dir, "config.yaml")
	if err := c.Save(file); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestLeafOverridesOfflineShowSavedPreferences(t *testing.T) {
	dir := t.TempDir()
	file := twoOverrideHeads(t, dir)
	run := func(args ...string) string {
		t.Helper()
		var err error
		out := captureStdout(t, func() {
			err = runCLI(t, append(args, "--config", file, "--data-dir", dir)...)
		})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(out), " ")
	}
	confirmation := run("leafs", "cores", "unchecked", "5")
	for _, want := range []string{"could not check", "alpha", "beta"} {
		if !strings.Contains(confirmation, want) {
			t.Errorf("offline confirmation lacks %q: %s", want, confirmation)
		}
	}
	table := run("leafs", "list")
	for _, want := range []string{"SERVER SLUG WEIGHT CORES AT ONCE", "alpha simulation 42 3 2", "alpha weight-only 19 - -", "beta study 65 4 1", "alpha unchecked - 5 -", "beta unchecked - 5 -"} {
		if !strings.Contains(table, want) {
			t.Errorf("offline preferences lack %q: %s", want, table)
		}
	}
}

func TestLeafOverridesUseTheServingHead(t *testing.T) {
	for _, command := range []string{"cores", "max-running"} {
		t.Run(command, func(t *testing.T) {
			var mu sync.Mutex
			var writes [][]string
			dir := stubManagement(t, map[string]http.HandlerFunc{
				"GET /api/v1/heads": func(w http.ResponseWriter, r *http.Request) {
					// A head can supply its own display name.
					fmt.Fprint(w, `{"heads":[{"name":"Server A","grpc_address":"alpha.test:443","leafs":[{"slug":"simulation"}]},{"name":"beta","grpc_address":"beta.test:443","leafs":[{"slug":"study"}]}]}`)
				},
				"PUT /api/v1/config": func(w http.ResponseWriter, r *http.Request) {
					var update struct{ Servers []struct{ Name string } }
					if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
						t.Error(err)
					}
					var names []string
					for _, server := range update.Servers {
						names = append(names, server.Name)
					}
					mu.Lock()
					writes = append(writes, names)
					mu.Unlock()
					fmt.Fprint(w, "{}")
				},
			})
			file := twoOverrideHeads(t, dir)
			before, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			run := func(slug string, flags ...string) error {
				return runCLI(t, append([]string{"leafs", command, slug, "2", "--config", file, "--data-dir", dir}, flags...)...)
			}
			if err := run("simulaton"); err == nil || !strings.Contains(err.Error(), "simulaton") || !strings.Contains(err.Error(), "simulation") {
				t.Errorf("unknown slug should be refused with known slugs, got %v", err)
			}
			if err := run("simulation", "--server", "beta"); err == nil || !strings.Contains(err.Error(), "study") {
				t.Errorf("wrong head should be refused with its own slugs, got %v", err)
			}
			if err := run("simulation"); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(writes) != 1 || len(writes[0]) != 1 || writes[0][0] != "alpha" {
				t.Errorf("PUT targets %v, want one write to alpha", writes)
			}
			if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
				t.Errorf("live edits should leave local writes to the daemon: %v", err)
			}
		})
	}
}

func TestLeafOverridesRejectAmbiguousServerName(t *testing.T) {
	dir := stubManagement(t, map[string]http.HandlerFunc{
		"GET /api/v1/heads": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"heads":[{"name":"same","grpc_address":"one.test:443","leafs":[]},{"name":"same","grpc_address":"one.test:8443","leafs":[{"slug":"simulation"}]}]}`)
		},
		"PUT /api/v1/config": func(w http.ResponseWriter, r *http.Request) {
			t.Error("wrote preferences to an ambiguous server name")
			fmt.Fprint(w, "{}")
		},
	})
	c := config.Defaults()
	c.DataDir = dir
	c.Servers = []config.ServerConfig{
		{Name: "same", GRPCAddress: "one.test:443"},
		{Name: "same", GRPCAddress: "one.test:8443"},
	}
	file := filepath.Join(dir, "config.yaml")
	if err := c.Save(file); err != nil {
		t.Fatal(err)
	}
	if err := runCLI(t, "leafs", "cores", "simulation", "3", "--config", file, "--data-dir", dir); err == nil || !strings.Contains(err.Error(), "same") {
		t.Errorf("expected ambiguous name error, got %v", err)
	}
}

func TestLeafOverridesRefuseBrokenCatalog(t *testing.T) {
	dir := stubManagement(t, map[string]http.HandlerFunc{
		"GET /api/v1/heads": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		},
		"PUT /api/v1/config": func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected write after a failed catalog lookup")
		},
	})
	file := twoOverrideHeads(t, dir)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := runCLI(t, "leafs", "cores", "simulation", "5", "--config", file, "--data-dir", dir); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("expected the catalog failure, got %v", err)
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
		t.Errorf("failed catalog read caused an offline save: %v", err)
	}
}

func TestLeafOverridesClearStaleSettingOnNamedServer(t *testing.T) {
	saved := make(chan string, 1)
	dir := stubManagement(t, map[string]http.HandlerFunc{
		"GET /api/v1/heads": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"heads":[{"name":"alpha","leafs":[]}]}`)
		},
		"PUT /api/v1/config": func(w http.ResponseWriter, r *http.Request) {
			var body bytes.Buffer
			if _, err := body.ReadFrom(r.Body); err != nil {
				t.Error(err)
			}
			saved <- body.String()
		},
	})
	file := twoOverrideHeads(t, dir)
	if err := runCLI(t, "leafs", "cores", "simulation", "default", "--server", "alpha", "--config", file, "--data-dir", dir); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-saved:
		if !strings.Contains(body, `"cores":{}`) || !strings.Contains(body, `"name":"alpha"`) || strings.Contains(body, "beta") {
			t.Errorf("unexpected reset payload: %s", body)
		}
	default:
		t.Error("stale setting was not cleared")
	}
}

func TestLeafOverridesExplainUnreachableCap(t *testing.T) {
	machine, servers := containerOnlyMachine()
	head := twoLeafHead()
	servers[0].LeafPreferences.MaxRunning = map[string]int{head.Leafs[0].Slug: 2}
	if err := json.Unmarshal([]byte(`{"max_running_override":2,"task_cores_min":2,"task_cores_max":2,"runs_at_once":1,"uncapped_runs_at_once":1,"runs_at_once_limit":"container VM memory budget"}`), &head.Leafs[0].CPU); err != nil {
		t.Fatal(err)
	}
	resp := &leafsAPIResponse{Heads: []leafsAPIHead{head}, Machine: machine}
	var list, doctor bytes.Buffer
	printLeafsTable(&list, resp, servers)
	checkLeafOverrides(&doctorReport{w: &doctor}, servers, resp)
	if strings.Contains(list.String(), "1*") || strings.Contains(list.String(), "* set by you") {
		t.Errorf("the cap of 2 is not what limited this leaf to 1:\n%s", list.String())
	}
	for _, out := range []string{list.String(), doctor.String()} {
		if !strings.Contains(out, "container VM memory budget") || !strings.Contains(out, "2") {
			t.Errorf("missing explanation of the cap and budget:\n%s", out)
		}
	}
}
