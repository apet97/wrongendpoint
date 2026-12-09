# WrongEndpoint Terraform provider

The provider manages an environment's portable declaration through the public
WrongEndpoint API. Provision the environment, destination and named credential
before applying this resource.

Set `WRONGENDPOINT_URL`, `WRONGENDPOINT_WORKSPACE` and
`WRONGENDPOINT_TOKEN` in the Terraform process environment. Use a token with
`workspace:admin`, `destinations:read`, `http-client:read` and
`http-client:write`. Set `WE_TERRAFORM_DOCUMENT_DIR` to the absolute directory
containing the desired `<environment-uuid>.yaml` file. The checked-in example
hashes the file with `filesha256`. Terraform state contains its hash, the
environment, the plan digest and the active version.

Build packages with `./package.sh 0.1.0 /absolute/output-directory`. The five
ZIPs cover Linux AMD64 and ARM64, macOS AMD64 and ARM64, and Windows AMD64.
Place the ZIPs in a Terraform filesystem mirror under
`registry.terraform.io/apet97/wrongendpoint` and configure that mirror in
your Terraform CLI configuration. Run `terraform init` in the example and
supply the target UUID as `environment_id`.

Use `terraform plan -out=reviewed.plan` and review the proposed version
before `terraform apply reviewed.plan`. Refresh re-reads current server
state. A new plan detects out-of-band edits and can restore the declared
state. Import with `terraform import wrongendpoint_configuration.integration
<environment-uuid>`. Destroy removes the managed resources by applying a new
empty configuration version. You can continue using the environment and its
separately provisioned destinations and credentials.
