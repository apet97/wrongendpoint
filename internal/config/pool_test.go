package config

import (
	"strings"
	"testing"
)

func TestPoolSizeMustFitPostgresPoolType(t *testing.T) {
	t.Setenv("WE_DATABASE_URL", "postgres://localhost/test")
	t.Setenv("WE_SECRET_KEY", "ZTJlLW9ubHkta2V5LWRvLW5vdC11c2UtaW4tcHJvZCE=")
	for _, v := range []string{"0", "2147483648"} {
		t.Setenv("WE_DB_MAX_CONNS", v)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "WE_DB_MAX_CONNS") {
			t.Errorf("pool size %s: %v", v, err)
		}
	}
}
