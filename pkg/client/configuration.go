package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

type ConfigurationInput struct {
	Document            string `json:"document,omitempty"`
	SourceEnvironmentID string `json:"source_environment_id,omitempty"`
	SourceVersion       int64  `json:"source_version,omitempty"`
}

type ConfigurationChange struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action"`
}

type ConfigurationPlan struct {
	Version  int64                 `json:"version"`
	Digest   string                `json:"digest"`
	Approval string                `json:"approval"`
	Changes  []ConfigurationChange `json:"changes"`
	Desired  json.RawMessage       `json:"desired"`
}

type ConfigurationApplied struct {
	Version int64 `json:"version"`
	Changed bool  `json:"changed"`
}

func configurationPath(env, action string) string {
	return "/environments/" + url.PathEscape(env) + "/configuration/" + action
}

func (c *Client) PlanConfiguration(ctx context.Context, env string, input ConfigurationInput) (out ConfigurationPlan, err error) {
	err = c.Do(ctx, http.MethodPost, configurationPath(env, "plan"), nil, input, &out)
	return
}

func (c *Client) ApplyConfiguration(ctx context.Context, env, key string, input ConfigurationInput, plan ConfigurationPlan) (out ConfigurationApplied, err error) {
	in := struct {
		ConfigurationInput
		Digest   string `json:"digest"`
		Approval string `json:"approval"`
	}{input, plan.Digest, plan.Approval}
	err = c.do(ctx, http.MethodPost, configurationPath(env, "apply"), nil, in, &out, key)
	return
}

type GitConfiguration struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	Commit     string `json:"commit"`
	Path       string `json:"path"`
}

func (c *Client) GitConfiguration(ctx context.Context, in GitConfiguration) (out json.RawMessage, err error) {
	err = c.Do(ctx, http.MethodPost, "/configuration/git", nil, in, &out)
	return
}
