package fixture

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var fullID = regexp.MustCompile("^[0-9a-f]{64}$")

// Container checks the immutable ID, provisioning label and the complete
// published PostgreSQL binding. Names, short IDs and wildcard binds are refused.
// Both Docker lookups share the caller's context.
func Container(ctx context.Context, id, raw string) error {
	u, err := URL(raw)
	if err != nil {
		return err
	}
	owner, err := Owner()
	if err != nil {
		return err
	}
	if !fullID.MatchString(id) || id != os.Getenv("WE_FIXTURE_CONTAINER_ID") {
		return errors.New("full allocated container ID required")
	}
	// A port on a remote Docker daemon does not identify the local database.
	if host := os.Getenv("DOCKER_HOST"); host != "" && !strings.HasPrefix(host, "unix:///") {
		return errors.New("fixture requires a local Docker socket")
	}
	inspect := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "docker", args...)
		// Bound pipe cleanup if a subprocess inherits the command's output.
		cmd.WaitDelay = 100 * time.Millisecond
		return cmd.Output()
	}
	endpoint, err := inspect("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(endpoint)), "unix:///") {
		return errors.New("fixture requires a local Docker context")
	}
	data, err := inspect("inspect", "--type", "container", "--format", `[{{json .Id}},{{json (index .Config.Labels "org.wrongendpoint.fixture-owner")}},{{json (index .NetworkSettings.Ports "5432/tcp")}}]`, id)
	if err != nil {
		return errors.New("cannot inspect fixture container")
	}
	var fields []json.RawMessage
	var actual, label string
	var bindings []struct {
		HostIP   string
		HostPort string
	}
	if json.Unmarshal(data, &fields) != nil || len(fields) != 3 ||
		json.Unmarshal(fields[0], &actual) != nil || json.Unmarshal(fields[1], &label) != nil ||
		json.Unmarshal(fields[2], &bindings) != nil || len(bindings) != 1 ||
		actual != id || label != owner || bindings[0].HostIP != u.Hostname() || bindings[0].HostPort != u.Port() {
		return errors.New("fixture container identity, owner or port mismatch")
	}
	return nil
}
