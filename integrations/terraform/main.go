package main

import (
	"context"
	"fmt"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
)

const address = "registry.terraform.io/apet97/wrongendpoint"

var version = "dev"

func main() {
	err := providerserver.Serve(context.Background(), newProvider, providerserver.ServeOpts{Address: address})
	if err != nil {
		fmt.Fprintln(os.Stderr, "WrongEndpoint provider server failed")
		os.Exit(1)
	}
}
