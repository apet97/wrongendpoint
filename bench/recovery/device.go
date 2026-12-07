package recovery

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

type deviceIO struct {
	ReadBytes  int64 `json:"read_bytes"`
	WriteBytes int64 `json:"write_bytes"`
	Reads      int64 `json:"reads"`
	Writes     int64 `json:"writes"`
}

var deviceNumber = regexp.MustCompile(`^[0-9]+:[0-9]+$`)

// Read the allocated database container's cgroup v2 counters. Preserve each
// device separately since block devices may be stacked. No host-wide fallback.
func readDeviceIO(ctx context.Context) map[string]deviceIO {
	id := os.Getenv("WE_FIXTURE_CONTAINER_ID")
	if id == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if fixture.Container(ctx, id, os.Getenv("WE_TEST_DATABASE_URL")) != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, "docker", "exec", id, "cat", "/sys/fs/cgroup/io.stat")
	cmd.WaitDelay = 100 * time.Millisecond
	data, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseDeviceIO(string(data))
}

func parseDeviceIO(raw string) map[string]deviceIO {
	devices := map[string]deviceIO{}
	for line := range strings.Lines(raw) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if !deviceNumber.MatchString(fields[0]) {
			return nil
		}
		var dev deviceIO
		keys := map[string]*int64{"rbytes": &dev.ReadBytes, "wbytes": &dev.WriteBytes, "rios": &dev.Reads, "wios": &dev.Writes}
		for _, f := range fields[1:] {
			k, v, _ := strings.Cut(f, "=")
			value := keys[k]
			if value == nil {
				continue
			}
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return nil
			}
			*value = n
			delete(keys, k)
		}
		if len(keys) != 0 {
			return nil
		}
		devices[fields[0]] = dev
	}
	return devices
}
