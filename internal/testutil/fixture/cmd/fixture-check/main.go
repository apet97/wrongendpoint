// Command fixture-check shares the benchmark guards with shell and Python fixtures.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

func check() error {
	if len(os.Args) == 3 && os.Args[1] == "save-report" {
		path := os.Args[2]
		dir := os.Getenv("WE_FIXTURE_OUTPUT_DIR")
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) != dir {
			return errors.New("expected a file in the allocated output directory")
		}
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return errors.New("could not read report")
		}
		return fixture.WriteReport(dir, filepath.Base(path), data)
	}
	if len(os.Args) != 2 {
		return errors.New("expected fixture check mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	if os.Args[1] != "output" {
		u, err := fixture.URL(raw)
		if err != nil {
			return err
		}
		if consumer, supplied := os.LookupEnv("WE_FIXTURE_CONSUMER_URL"); supplied {
			parsed, err := fixture.URL(consumer)
			if err != nil || parsed.String() != u.String() {
				return errors.New("inconsistent fixture database connection")
			}
		}
		raw = u.String()
	}
	switch os.Args[1] {
	case "container":
		if err := fixture.Container(ctx, os.Getenv("WE_FIXTURE_CONTAINER_ID"), raw); err != nil {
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
