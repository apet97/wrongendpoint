package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/configuration/gitsync"
	"github.com/apet97/wrongendpoint/pkg/client"
	"github.com/spf13/cobra"
)

func (a *app) configurationCmd() *cobra.Command {
	root := &cobra.Command{Use: "configuration", Short: "Review and apply portable environment configuration"}
	var file, repo string
	var git client.GitConfiguration
	var source string
	var version int64
	var approval, digest, key, reviewedFile string
	type reviewed struct {
		EnvironmentID string                    `json:"environment_id"`
		Plan          client.ConfigurationPlan  `json:"plan"`
		Input         client.ConfigurationInput `json:"input"`
	}
	sourceFlags := func(cmd *cobra.Command) {
		f := cmd.Flags()
		f.StringVar(&file, "file", "", "YAML or JSON document")
		f.StringVar(&repo, "local-repository", "", "Absolute path to a trusted local repository")
		f.StringVar(&git.Repository, "repository", "", "Server-enrolled remote repository")
		f.StringVar(&git.Ref, "ref", "", "Exact remote ref, such as refs/heads/main")
		f.StringVar(&git.Commit, "commit", "", "Pinned commit")
		f.StringVar(&git.Path, "path", "", "Git path to the portable document")
		f.StringVar(&source, "source-environment", "", "Source environment for promotion")
		f.Int64Var(&version, "source-version", 0, "Version to promote or restore")
	}
	input := func(cmd *cobra.Command, c *client.Client) (client.ConfigurationInput, error) {
		if version > 0 && repo == "" && git.Repository == "" && file == "" {
			return client.ConfigurationInput{SourceEnvironmentID: source, SourceVersion: version}, nil
		}
		if source != "" || version != 0 {
			return client.ConfigurationInput{}, errors.New("select one configuration source")
		}
		switch {
		case file != "" && repo == "" && git.Repository == "":
			f, err := os.Open(file)
			if err != nil {
				return client.ConfigurationInput{}, err
			}
			defer f.Close()
			raw, err := io.ReadAll(io.LimitReader(f, configuration.MaxDocumentBytes+1))
			if err != nil {
				return client.ConfigurationInput{}, err
			}
			d, err := configuration.Parse(string(raw))
			if err != nil {
				return client.ConfigurationInput{}, err
			}
			b, err := json.Marshal(d)
			return client.ConfigurationInput{Document: string(b)}, err
		case repo != "" && file == "" && git.Repository == "":
			d, err := gitsync.LocalGit(cmd.Context(), repo, git.Commit, git.Path)
			if err != nil {
				return client.ConfigurationInput{}, err
			}
			b, err := json.Marshal(d)
			return client.ConfigurationInput{Document: string(b)}, err
		case git.Repository != "" && file == "" && repo == "":
			b, err := c.GitConfiguration(cmd.Context(), git)
			return client.ConfigurationInput{Document: string(b)}, err
		default:
			return client.ConfigurationInput{}, errors.New("select one configuration source")
		}
	}
	plan := &cobra.Command{Use: "plan <environment-id>", Short: "Review the exact changes", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		in, err := input(cmd, c)
		if err != nil {
			return err
		}
		out, err := c.PlanConfiguration(cmd.Context(), args[0], in)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(reviewed{args[0], out, in})
	}}
	sourceFlags(plan)
	apply := &cobra.Command{Use: "apply <environment-id>", Short: "Apply a reviewed plan", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := a.client()
		if err != nil {
			return err
		}
		var review reviewed
		if reviewedFile != "" {
			if file != "" || repo != "" || git.Repository != "" || source != "" || version != 0 || approval != "" || digest != "" {
				return errors.New("use the reviewed plan file alone")
			}
			f, err := os.Open(reviewedFile)
			if err != nil {
				return err
			}
			defer f.Close()
			dec := json.NewDecoder(io.LimitReader(f, 384<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&review); err != nil || review.EnvironmentID != args[0] {
				return errors.New("provide the reviewed plan for this environment")
			}
		} else {
			in, err := input(cmd, c)
			if err != nil {
				return err
			}
			review = reviewed{args[0], client.ConfigurationPlan{Approval: approval, Digest: digest}, in}
		}
		out, err := c.ApplyConfiguration(cmd.Context(), args[0], key, review.Input, review.Plan)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}}
	sourceFlags(apply)
	apply.Flags().StringVar(&approval, "approval", "", "Approval returned by plan")
	apply.Flags().StringVar(&digest, "digest", "", "Digest returned by plan")
	apply.Flags().StringVar(&key, "idempotency-key", "", "Retry key for this apply")
	apply.Flags().StringVar(&reviewedFile, "reviewed-plan", "", "JSON output from configuration plan")
	_ = apply.MarkFlagRequired("idempotency-key")
	root.AddCommand(plan, apply)
	return root
}
