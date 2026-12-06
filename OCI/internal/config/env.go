package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// EnvPrefix is the prefix for environment overrides.
const EnvPrefix = "REGPROXY_"

// ApplyEnv overrides configuration from the environment.
//
// Container deployments cannot easily mount and rewrite a config file per
// environment, and the settings most likely to differ — store size, listen
// address, concurrency, pacing — are exactly the ones an operator wants to
// tune per host without editing tracked files.
//
// Every scalar in the config is overridable. Upstream lists are deliberately
// not: adding an upstream changes routing, and reconstructing a list from flat
// variables would be guesswork. Upstream credentials are the exception, since
// a secret belongs in the environment and not on disk.
func (c *Config) ApplyEnv() error {
	var errs []string
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	// Strings.
	stringVar(&c.Listen, "LISTEN")
	stringVar(&c.Store.Root, "STORE_ROOT")
	stringVar(&c.DefaultUpstream, "DEFAULT_UPSTREAM")
	stringVar(&c.Metrics.Listen, "METRICS_LISTEN")
	stringVar(&c.Auth.HtpasswdFile, "AUTH_HTPASSWD_FILE")

	// Sizes and durations.
	sizeVar(&c.Store.MaxSize, "STORE_MAX_SIZE", fail)
	durVar(&c.Store.UnreferencedTTL, "STORE_UNREFERENCED_TTL", fail)
	durVar(&c.TagTTL, "TAG_TTL", fail)
	durVar(&c.FetchTimeout, "FETCH_TIMEOUT", fail)
	durVar(&c.GCInterval, "GC_INTERVAL", fail)

	// Limits.
	sizeVar(&c.Limits.MaxBlobBytes, "MAX_BLOB_BYTES", fail)
	intVar(&c.Limits.MaxUpstreamConcurrent, "MAX_UPSTREAM_CONCURRENT", fail)
	intVar(&c.Limits.MaxClientConcurrent, "MAX_CLIENT_CONCURRENT", fail)
	intVar(&c.Limits.RateBurst, "RATE_BURST", fail)
	floatVar(&c.Limits.RatePerSecond, "RATE_PER_SECOND", fail)

	// Upstream credentials, keyed by upstream name:
	// REGPROXY_UPSTREAM_GHCR_IO_TOKEN_FILE=/run/secrets/ghcr
	for i := range c.Upstream {
		u := &c.Upstream[i]
		key := upstreamEnvKey(u.Name)

		stringVar(&u.TokenFile, key+"_TOKEN_FILE")
		stringVar(&u.Username, key+"_USERNAME")
		stringVar(&u.Password, key+"_PASSWORD")
		stringVar(&u.Host, key+"_HOST")

		if raw, ok := os.LookupEnv(EnvPrefix + key + "_INSECURE"); ok {
			b, err := strconv.ParseBool(raw)
			if err != nil {
				fail("%sINSECURE: %v", key, err)
			} else {
				u.Insecure = b
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid environment override(s):\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

// upstreamEnvKey converts an upstream name into an environment variable
// fragment: "ghcr.io" becomes "GHCR_IO".
func upstreamEnvKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return "UPSTREAM_" + b.String()
}

func stringVar(dst *string, key string) {
	if v, ok := os.LookupEnv(EnvPrefix + key); ok {
		*dst = v
	}
}

func int64Var(dst *int64, key string, fail func(string, ...any)) {
	v, ok := os.LookupEnv(EnvPrefix + key)
	if !ok {
		return
	}
	n, err := parseSize(v)
	if err != nil {
		fail("%s: %v", key, err)
		return
	}
	*dst = n
}

// sizeVar applies a human-readable size from the environment.
func sizeVar(dst *Size, key string, fail func(string, ...any)) {
	v, ok := os.LookupEnv(EnvPrefix + key)
	if !ok {
		return
	}
	n, err := ParseSize(v)
	if err != nil {
		fail("%s: %v", key, err)
		return
	}
	*dst = Size(n)
}

func intVar(dst *int, key string, fail func(string, ...any)) {
	v, ok := os.LookupEnv(EnvPrefix + key)
	if !ok {
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		fail("%s: %q is not an integer", key, v)
		return
	}
	*dst = n
}

func floatVar(dst *float64, key string, fail func(string, ...any)) {
	v, ok := os.LookupEnv(EnvPrefix + key)
	if !ok {
		return
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		fail("%s: %q is not a number", key, v)
		return
	}
	*dst = f
}

func durVar(dst *time.Duration, key string, fail func(string, ...any)) {
	v, ok := os.LookupEnv(EnvPrefix + key)
	if !ok {
		return
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		fail("%s: %q is not a duration (try 30s, 10m, 168h)", key, v)
		return
	}
	*dst = d
}

// parseSize delegates to the shared parser so the file and the environment
// accept exactly the same syntax.
func parseSize(v string) (int64, error) { return ParseSize(v) }
