// Command fixture-check shares the benchmark guards with shell and Python fixtures.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

func check() error {
	if len(os.Args) != 2 {
		return errors.New("expected fixture check mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	switch os.Args[1] {
	case "container":
		if err := fixture.Container(os.Getenv("WE_FIXTURE_CONTAINER_ID"), raw); err != nil {
			return err
		}
		return fixture.DedicatedCluster(ctx, raw)
	case "fresh", "database":
	case "output":
		return fixture.Output(os.Getenv("WE_FIXTURE_OUTPUT_DIR"))
	default:
		return errors.New("unknown fixture check")
	}
	c, err := fixture.Open(ctx, raw, os.Args[1] == "fresh")
	if err != nil {
		return err
	}
	return c.Close(ctx)
}
func main() {
	if err := check(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
