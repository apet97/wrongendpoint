package integration

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestTerraformProviderLifecycle(t *testing.T) {
	terraform, err := exec.LookPath("terraform")
	if err != nil {
		t.Fatal("Terraform is required for the native provider lifecycle")
	}
	f := newFixture(t, testutil.Options{})
	f.destination("Orders", newSink(t).URL, nil)
	env, _ := createConfigEnvironment(f, "Sandbox")
	token := f.c.Post("/tokens", map[string]any{"name": "native Terraform", "scopes": []string{"*"}}).Want(201).Str("secret")
	root := t.TempDir()
	work := filepath.Join(root, "work")
	mirror := filepath.Join(root, "mirror")
	platform := filepath.Join(mirror, "registry.terraform.io", "apet97", "wrongendpoint", "0.1.0", runtime.GOOS+"_"+runtime.GOARCH)
	for _, dir := range []string{platform, work} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	provider := filepath.Join(platform, "terraform-provider-wrongendpoint_v0.1.0")
	if runtime.GOOS == "windows" {
		provider += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", provider, ".")
	build.Dir = "../../integrations/terraform"
	if raw, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build provider: %v %s", err, raw)
	}
	write := func(path, stringValue string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(stringValue), 0600); err != nil {
			t.Fatal(err)
		}
	}
	main, err := os.ReadFile("../../integrations/terraform/examples/basic/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(work, "main.tf"), string(main))
	doc := filepath.Join(work, env+".yaml")
	write(doc, portableFixture)
	settings := filepath.Join(root, "terraform.rc")
	write(settings, "provider_installation {\n filesystem_mirror {\n path = "+strconv.Quote(mirror)+"\n include = [\"apet97/wrongendpoint\"]\n }\n}\n")
	run := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), terraform, args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "TF_CLI_CONFIG_FILE="+settings, "TF_IN_AUTOMATION=1", "TF_INPUT=0",
			"CHECKPOINT_DISABLE=1", "WE_TERRAFORM_DOCUMENT_DIR="+work, "WRONGENDPOINT_URL="+f.env.BaseURL,
			"WRONGENDPOINT_TOKEN="+token, "WRONGENDPOINT_WORKSPACE="+f.c.Workspace, "TF_VAR_environment_id="+env)
		raw, err := cmd.CombinedOutput()
		for _, canary := range []string{token, portableSecret} {
			if bytes.Contains(raw, []byte(canary)) {
				t.Fatal("a credential was printed by Terraform")
			}
		}
		if err != nil {
			t.Fatalf("terraform %s: %v\n%s", args[0], err, raw)
		}
		return raw
	}
	inspect := func(raw []byte) {
		t.Helper()
		for _, canary := range []string{token, portableSecret, "auth_profiles", "Receiver"} {
			if bytes.Contains(raw, []byte(canary)) {
				t.Fatal("a credential or document was retained in provider bytes")
			}
		}
	}
	inspectState := func() {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(work, "terraform.tfstate"))
		if err != nil {
			t.Fatal(err)
		}
		inspect(raw)
	}
	inspectPlan := func(name string) {
		t.Helper()
		inspect(run("show", "-json", name))
		archive, err := zip.OpenReader(filepath.Join(work, name))
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		for _, file := range archive.File {
			r, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(r)
			r.Close()
			if err != nil {
				t.Fatal(err)
			}
			inspect(raw)
		}
	}
	run("init", "-input=false", "-no-color")
	run("plan", "-out=create.plan", "-no-color")
	inspectPlan("create.plan")
	run("apply", "-no-color", "create.plan")
	inspectState()
	if second := run("plan", "-no-color", "-detailed-exitcode"); !bytes.Contains(second, []byte("No changes")) {
		t.Fatal("second Terraform plan did not converge")
	}
	run("state", "rm", "wrongendpoint_configuration.integration")
	run("import", "-no-color", "wrongendpoint_configuration.integration", env)
	run("apply", "-auto-approve", "-no-color")
	changed := strings.Replace(portableFixture, "method: HEAD", "method: OPTIONS", 1)
	write(doc, changed)
	run("plan", "-no-color", "-out=change.plan")
	inspectPlan("change.plan")
	run("apply", "-no-color", "change.plan")
	// Reset the desired resource externally, then let native refresh observe it.
	base := configBase(env)
	rollback := map[string]any{"source_version": 1}
	configApplyClient(f.c, "rollback-tf").Post(base+"/apply", reviewedConfig(f.c, base, rollback)).Want(200)
	run("apply", "-refresh-only", "-auto-approve", "-no-color")
	before := run("state", "show", "-no-color", "wrongendpoint_configuration.integration")
	if !bytes.Contains(before, []byte("version         = 3")) && !bytes.Contains(before, []byte("version          = 3")) {
		t.Fatal("refresh did not observe the rollback version")
	}
	run("apply", "-auto-approve", "-no-color")
	inspectState()
	if countRows(f, `SELECT count(*) FROM client_requests WHERE definition->>'method'='OPTIONS'`) != 1 {
		t.Fatal("post-rollback repair did not converge to the desired receiver request")
	}
	run("plan", "-destroy", "-out=detach.plan", "-no-color")
	inspectPlan("detach.plan")
	var requestID string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM client_requests WHERE definition->>'method'='OPTIONS'`).Scan(&requestID); err != nil {
		t.Fatal(err)
	}
	path := "/http-client/requests/" + requestID
	request, err := f.env.App.Store.ClientRequest(t.Context(), f.c.Workspace, requestID, false)
	if err != nil {
		t.Fatal(err)
	}
	edit := struct {
		api.ClientRequestInput
		Revision int64 `json:"revision"`
	}{request.ClientRequestInput, request.Revision}
	edit.Name = "edited after saved destroy plan"
	f.c.Do("PUT", path, edit).Want(200)
	run("apply", "-no-color", "detach.plan")

	if countRows(f, `SELECT count(*) FROM client_requests WHERE id=$1 AND definition->>'name'='edited after saved destroy plan'`, requestID) != 1 {
		t.Fatal("saved destroy plan removed or rewrote the out-of-band edit")
	}

}
