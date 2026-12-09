package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/client"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type configurationResource struct{ installation }

var (
	_               resource.ResourceWithConfigure   = (*configurationResource)(nil)
	_               resource.ResourceWithImportState = (*configurationResource)(nil)
	_               resource.ResourceWithModifyPlan  = (*configurationResource)(nil)
	checksumPattern                                  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func validID(id string) bool { return ids.Valid(id) }

type configurationModel struct {
	Environment types.String `tfsdk:"environment_id"`
	Checksum    types.String `tfsdk:"document_sha256"`
	Review      types.String `tfsdk:"review_digest"`
	Version     types.Int64  `tfsdk:"version"`
}

func (*configurationResource) Metadata(_ context.Context, r resource.MetadataRequest, o *resource.MetadataResponse) {
	o.TypeName = r.ProviderTypeName + "_configuration"
}

func (*configurationResource) Schema(_ context.Context, _ resource.SchemaRequest, o *resource.SchemaResponse) {
	o.Schema = schema.Schema{Description: "Manages one complete portable environment configuration.", Attributes: map[string]schema.Attribute{
		"environment_id": schema.StringAttribute{Required: true, Description: "UUID of an existing environment.",
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}},
		"document_sha256": schema.StringAttribute{Required: true, Description: "SHA-256 of the reviewed <environment UUID>.yaml file."},
		"review_digest":   schema.StringAttribute{Computed: true, Description: "Digest of the plan reviewed for apply."},
		"version":         schema.Int64Attribute{Computed: true, Description: "Active WrongEndpoint configuration version."},
	}}
}

func (r *configurationResource) Configure(_ context.Context, req resource.ConfigureRequest, out *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	i, ok := req.ProviderData.(installation)
	if !ok {
		out.Diagnostics.AddError("WrongEndpoint provider unavailable", "Configure its installation connection.")
		return
	}
	r.installation = i
}

func (r *configurationResource) input(m configurationModel, requireChecksum bool) (client.ConfigurationInput, error) {
	var in client.ConfigurationInput
	env := m.Environment.ValueString()
	if !validID(env) {
		return in, errors.New("a valid environment UUID is required")
	}
	f, err := os.OpenRoot(r.documentDir)
	if err != nil {
		return in, errors.New("open the configured document directory")
	}
	defer f.Close()
	doc, err := f.Open(env + ".yaml")
	if err != nil {
		return in, errors.New("provide the environment document in the configured directory")
	}
	defer doc.Close()
	info, err := doc.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return in, errors.New("the environment document must be a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(doc, configuration.MaxDocumentBytes+1))
	if err != nil || len(raw) > configuration.MaxDocumentBytes {
		return in, errors.New("read the bounded environment document")
	}
	if requireChecksum && (!checksumPattern.MatchString(m.Checksum.ValueString()) || configuration.FileSHA256(raw) != m.Checksum.ValueString()) {
		return in, errors.New("the file does not match document_sha256")
	}
	d, err := configuration.Parse(string(raw))
	if err != nil {
		return in, err
	}
	canonical, err := json.Marshal(d)
	in.Document = string(canonical)
	return in, err
}

func (r *configurationResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, out *resource.ModifyPlanResponse) {
	if r.client == nil || req.Plan.Raw.IsNull() {
		return
	}
	var plan, prior configurationModel
	out.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if !req.State.Raw.IsNull() {
		out.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	}
	if out.Diagnostics.HasError() || plan.Environment.IsUnknown() || plan.Checksum.IsUnknown() {
		return
	}
	in, err := r.input(plan, true)
	if err != nil {
		out.Diagnostics.AddError("Configuration document rejected", err.Error())
		return
	}
	review, err := r.client.PlanConfiguration(ctx, plan.Environment.ValueString(), in)
	if err != nil {
		out.Diagnostics.AddError("Configuration plan unavailable", "Check access and environment references.")
		return
	}
	plan.Version = types.Int64Value(review.Version)
	plan.Review = prior.Review
	if len(review.Changes) > 0 {
		plan.Version = types.Int64Value(review.Version + 1)
		plan.Review = types.StringValue(review.Digest)
	}
	out.Diagnostics.Append(out.Plan.Set(ctx, &plan)...)
}

func (r *configurationResource) apply(ctx context.Context, m *configurationModel, d *diag.Diagnostics) {
	in, err := r.input(*m, true)
	if err != nil {
		d.AddError("Configuration document rejected", err.Error())
		return
	}
	env := m.Environment.ValueString()
	plan, err := r.client.PlanConfiguration(ctx, env, in)
	if err != nil {
		d.AddError("Configuration plan unavailable", "Check access and environment references.")
		return
	}
	if len(plan.Changes) > 0 && (m.Review.ValueString() != plan.Digest || m.Version.ValueInt64() != plan.Version+1) {
		d.AddError("Configuration changed since plan", "Generate and review a new Terraform plan.")
		return
	}
	if len(plan.Changes) == 0 && !m.Version.IsUnknown() && m.Version.ValueInt64() != plan.Version {
		d.AddError("Configuration version changed since plan", "Refresh and review a new Terraform plan.")
		return
	}
	if len(plan.Changes) > 0 {
		key := "terraform:" + plan.Digest + ":" + strconv.FormatInt(plan.Version, 10)
		v, err := r.client.ApplyConfiguration(ctx, env, key, in, plan)
		if err != nil {
			d.AddError("Configuration apply failed", "Refresh and review the installation state.")
			return
		}
		m.Version = types.Int64Value(v.Version)
	} else {
		m.Version = types.Int64Value(plan.Version)
	}
}

func (r *configurationResource) Create(ctx context.Context, req resource.CreateRequest, out *resource.CreateResponse) {
	var m configurationModel
	out.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if out.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, &m, &out.Diagnostics)
	if !out.Diagnostics.HasError() {
		out.Diagnostics.Append(out.State.Set(ctx, &m)...)
	}
}

func (r *configurationResource) Update(ctx context.Context, req resource.UpdateRequest, out *resource.UpdateResponse) {
	var m configurationModel
	out.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if out.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, &m, &out.Diagnostics)
	if !out.Diagnostics.HasError() {
		out.Diagnostics.Append(out.State.Set(ctx, &m)...)
	}
}

func (r *configurationResource) Read(ctx context.Context, req resource.ReadRequest, out *resource.ReadResponse) {
	var m configurationModel
	out.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if out.Diagnostics.HasError() {
		return
	}
	in, err := r.input(m, false)
	if err != nil {
		out.Diagnostics.AddError("Configuration document unavailable", err.Error())
		return
	}
	review, err := r.client.PlanConfiguration(ctx, m.Environment.ValueString(), in)
	if err != nil {
		out.Diagnostics.AddError("Configuration refresh failed", "Check the environment and resource references.")
		return
	}
	m.Version = types.Int64Value(review.Version)
	if len(review.Changes) > 0 {
		m.Review = types.StringNull()
	}
	out.Diagnostics.Append(out.State.Set(ctx, &m)...)
}

func (r *configurationResource) Delete(ctx context.Context, req resource.DeleteRequest, out *resource.DeleteResponse) {
	var m configurationModel
	out.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if out.Diagnostics.HasError() {
		return
	}
	env := m.Environment.ValueString()
	in := client.ConfigurationInput{Document: `{"version":1}`}
	plan, err := r.client.PlanConfiguration(ctx, env, in)
	if err != nil || plan.Version != m.Version.ValueInt64() {
		out.Diagnostics.AddError("Configuration changed before removal", "Refresh and review the environment before removing its managed resources.")
		return
	}
	if len(plan.Changes) > 0 {
		_, err = r.client.ApplyConfiguration(ctx, env, "terraform-destroy:"+plan.Digest, in, plan)
		if err != nil {
			out.Diagnostics.AddError("Configuration removal failed", "Refresh and review the installation state.")
		}
	}
}

func (*configurationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, out *resource.ImportStateResponse) {
	if !validID(req.ID) {
		out.Diagnostics.AddError("Invalid import ID", "Specify an environment UUID.")
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("environment_id"), req, out)
}
