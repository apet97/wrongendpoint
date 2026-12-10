package main

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"

	"github.com/apet97/wrongendpoint/pkg/client"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type wrongEndpointProvider struct{}

func newProvider() provider.Provider { return wrongEndpointProvider{} }

func (wrongEndpointProvider) Metadata(_ context.Context, _ provider.MetadataRequest, r *provider.MetadataResponse) {
	r.TypeName, r.Version = "wrongendpoint", version
}
func (wrongEndpointProvider) Schema(_ context.Context, _ provider.SchemaRequest, r *provider.SchemaResponse) {
	r.Schema = schema.Schema{Description: "WrongEndpoint portable environment configuration. Connection credentials are supplied through environment variables."}
}
func (wrongEndpointProvider) DataSources(context.Context) []func() datasource.DataSource { return nil }
func (wrongEndpointProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{func() resource.Resource { return &configurationResource{} }}
}

type installation struct {
	client      *client.Client
	documentDir string
}

func (wrongEndpointProvider) Configure(_ context.Context, _ provider.ConfigureRequest, r *provider.ConfigureResponse) {
	base, err := url.Parse(os.Getenv("WRONGENDPOINT_URL"))
	token, workspace := os.Getenv("WRONGENDPOINT_TOKEN"), os.Getenv("WRONGENDPOINT_WORKSPACE")
	dir := os.Getenv("WE_TERRAFORM_DOCUMENT_DIR")
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" ||
		(base.Path != "" && base.Path != "/") || token == "" || !validID(workspace) || !filepath.IsAbs(dir) {
		r.Diagnostics.AddError("WrongEndpoint provider configuration", "Set the installation URL, workspace UUID, API token and absolute document directory in the provider environment.")
		return
	}
	ip, _ := netip.ParseAddr(base.Hostname())
	if base.Scheme != "https" && (base.Scheme != "http" || !ip.IsLoopback()) {
		r.Diagnostics.AddError("WrongEndpoint provider URL", "Use HTTPS or a literal HTTP loopback address.")
		return
	}
	c := client.New(base.String(), token)
	c.WorkspaceID = workspace
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	c.HTTP.Transport = tr
	c.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r.ResourceData = installation{c, dir}
}
