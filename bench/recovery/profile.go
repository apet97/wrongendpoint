package recovery

// ServerEnv is the isolated process environment shared by the chaos controls
// and directed drain. Only the allocated receiver is an outbound destination.
func ServerEnv(database, base, sinkPort, setupToken string) []string {
	return []string{"WE_DATABASE_URL=" + database, "WE_BASE_URL=" + base, "WE_INGEST_BASE_URL=" + base,
		"WE_SECRET_KEY=Y2hhb3Mtb25seS1rZXktbm90LWZvci1wcm9kLTAwMDE=", "WE_SETUP_TOKEN=" + setupToken,
		"WE_OUTBOUND_MODE=trusted", "WE_OUTBOUND_ALLOW_HOSTS=127.0.0.1", "WE_OUTBOUND_ALLOW_PORTS=" + sinkPort,
		"WE_LOG_LEVEL=warn", "WE_DEFAULT_INGEST_RATE_PER_SEC=100000", "WE_API_RATE_PER_SEC=100000", "WE_DB_MAX_CONNS=10",
		"WE_WORKER_CONCURRENCY=32", "WE_WORKER_POLL_INTERVAL_MS=200", "WE_LEASE_MARGIN_SECONDS=1", "WE_SHUTDOWN_GRACE_SECONDS=2"}
}
