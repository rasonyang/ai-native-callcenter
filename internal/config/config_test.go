// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rasonyang/ai-native-callcenter/internal/flow"
)

func TestLoadDefaults(t *testing.T) {
	t.Setenv("AICC_ENV", "dev")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if c.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", c.HTTPAddr)
	}
	// M0: the dev FreeSWITCH listens on a non-stock ESL port.
	if c.ESLAddr != "127.0.0.1:18021" {
		t.Errorf("ESLAddr = %q, want 127.0.0.1:18021", c.ESLAddr)
	}
	if !c.IsDev() {
		t.Error("IsDev() = false, want true")
	}
	low, high, err := c.ExtensionPool()
	if err != nil || low != 1000 || high != 1999 {
		t.Errorf("ExtensionPool() = %d, %d, %v — want the documented 1000-1999", low, high, err)
	}
	if low, high, err := c.QueuePool(); err != nil || low != 7000 || high != 7999 {
		t.Errorf("QueuePool() = %d, %d, %v — want the documented 7000-7999", low, high, err)
	}
	if c.BotSilenceLimit != 30*time.Second {
		t.Errorf("BotSilenceLimit = %s, want the documented 30s", c.BotSilenceLimit)
	}
	if c.BotRTPDeadTimeout != 5*time.Second || c.BotFirstMediaTimeout != 30*time.Second {
		t.Errorf("bot media timeouts = %s, %s, want the documented 5s and 30s",
			c.BotRTPDeadTimeout, c.BotFirstMediaTimeout)
	}
	if c.SeedPassword != "aicc@123" {
		t.Errorf("SeedPassword = %q, want the documented aicc@123", c.SeedPassword)
	}
	// A national number with no country code is completed with this one before
	// it is compared with the do-not-call list or imported into a campaign, so
	// the default has to name somewhere rather than leave it ambiguous.
	if c.DefaultCountryCode != "1" {
		t.Errorf("DefaultCountryCode = %q, want 1", c.DefaultCountryCode)
	}
}

func TestDefaultCountryCode(t *testing.T) {
	tests := []struct {
		name    string
		value   *string
		want    string
		wantErr bool
	}{
		{name: "unset is 1", want: "1"},
		{name: "empty is unset", value: ptrTo(""), want: "1"},
		{name: "a deployment outside +1 sets its own", value: ptrTo("86"), want: "86"},
		{name: "a three-digit code", value: ptrTo("998"), want: "998"},
		{name: "a plus is refused, the code is bare digits", value: ptrTo("+86"), wantErr: true},
		{name: "a leading zero is refused", value: ptrTo("086"), wantErr: true},
		{name: "four digits is refused", value: ptrTo("1234"), wantErr: true},
		{name: "letters are refused", value: ptrTo("+one"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AICC_ENV", "dev")
			if tt.value == nil {
				t.Setenv("AICC_DEFAULT_COUNTRY_CODE", "")
				os.Unsetenv("AICC_DEFAULT_COUNTRY_CODE")
			} else {
				t.Setenv("AICC_DEFAULT_COUNTRY_CODE", *tt.value)
			}
			c, err := Load()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "AICC_DEFAULT_COUNTRY_CODE") {
					t.Fatalf("Load() error = %v, want one naming the setting", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if c.DefaultCountryCode != tt.want {
				t.Errorf("DefaultCountryCode = %q, want %q", c.DefaultCountryCode, tt.want)
			}
		})
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Setenv("AICC_ENV", "prod")
	t.Setenv("AICC_HTTP_ADDR", ":9999")
	t.Setenv("AICC_SESSION_TTL", "30m")
	t.Setenv("AICC_SECURE_COOKIES", "true")
	t.Setenv("AICC_DATABASE_MAX_CONNS", "42")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if c.HTTPAddr != ":9999" {
		t.Errorf("HTTPAddr = %q, want :9999", c.HTTPAddr)
	}
	if c.SessionTTL != 30*time.Minute {
		t.Errorf("SessionTTL = %s, want 30m", c.SessionTTL)
	}
	if !c.SecureCookies {
		t.Error("SecureCookies = false, want true")
	}
	if c.DatabaseMaxConns != 42 {
		t.Errorf("DatabaseMaxConns = %d, want 42", c.DatabaseMaxConns)
	}
	if c.IsDev() {
		t.Error("IsDev() = true, want false")
	}
}

func TestInstanceID(t *testing.T) {
	accepted := []string{"a", strings.Repeat("a", 64), "sw-1_a", "-", "_"}
	for _, id := range accepted {
		t.Run("accepted "+id, func(t *testing.T) {
			t.Setenv("AICC_INSTANCE_ID", id)
			c, err := Load()
			if err != nil {
				t.Fatalf("Load() error = %v, want %q accepted", err, id)
			}
			if c.InstanceID != id {
				t.Errorf("InstanceID = %q, want %q", c.InstanceID, id)
			}
		})
	}
	rejected := map[string]string{
		"65 characters": strings.Repeat("a", 65),
		"upper case":    "Sw1",
		"only spaces":   "   ",
	}
	for name, id := range rejected {
		t.Run("rejected "+name, func(t *testing.T) {
			t.Setenv("AICC_INSTANCE_ID", id)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AICC_INSTANCE_ID") {
				t.Fatalf("Load() error = %v, want one naming AICC_INSTANCE_ID", err)
			}
		})
	}
	t.Run("unset is empty", func(t *testing.T) {
		t.Setenv("AICC_INSTANCE_ID", "")
		c, err := Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if c.InstanceID != "" {
			t.Errorf("InstanceID = %q, want empty", c.InstanceID)
		}
	})
}

func TestBotMediaTimeouts(t *testing.T) {
	t.Setenv("AICC_BOT_RTP_DEAD_TIMEOUT", "0")
	t.Setenv("AICC_BOT_FIRST_MEDIA_TIMEOUT", "45s")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if c.BotRTPDeadTimeout != 0 || c.BotFirstMediaTimeout != 45*time.Second {
		t.Errorf("got %s, %s, want 0 (disabled) and 45s", c.BotRTPDeadTimeout, c.BotFirstMediaTimeout)
	}

	t.Setenv("AICC_BOT_FIRST_MEDIA_TIMEOUT", "-1s")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AICC_BOT_FIRST_MEDIA_TIMEOUT") {
		t.Errorf("a negative timeout was accepted: %v", err)
	}
}

func TestBotGreetingMediaWait(t *testing.T) {
	tests := []struct {
		name      string
		value     *string
		wantGated bool
		wantWait  time.Duration
		wantErr   bool
	}{
		{name: "unset greets immediately"},
		{name: "empty is unset", value: ptrTo("")},
		{name: "zero waits for media however long", value: ptrTo("0"), wantGated: true},
		{name: "a grace", value: ptrTo("3s"), wantGated: true, wantWait: 3 * time.Second},
		{name: "a malformed value is refused, not read as unset", value: ptrTo("3 s"), wantErr: true},
		{name: "negative is refused", value: ptrTo("-1s"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value == nil {
				t.Setenv("AICC_BOT_GREETING_MEDIA_WAIT", "")
				os.Unsetenv("AICC_BOT_GREETING_MEDIA_WAIT")
			} else {
				t.Setenv("AICC_BOT_GREETING_MEDIA_WAIT", *tt.value)
			}
			c, err := Load()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "AICC_BOT_GREETING_MEDIA_WAIT") {
					t.Fatalf("Load() error = %v, want one naming the setting", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if c.IsBotGreetingGated != tt.wantGated || c.BotGreetingMediaWait != tt.wantWait {
				t.Errorf("got gated=%v wait=%s, want gated=%v wait=%s",
					c.IsBotGreetingGated, c.BotGreetingMediaWait, tt.wantGated, tt.wantWait)
			}
		})
	}
}

func TestBotNoInputTimeout(t *testing.T) {
	tests := []struct {
		name    string
		value   *string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset is 8s", want: 8 * time.Second},
		{name: "empty is unset", value: ptrTo(""), want: 8 * time.Second},
		{name: "a value", value: ptrTo("15s"), want: 15 * time.Second},
		{name: "the lower bound", value: ptrTo("2s"), want: 2 * time.Second},
		{name: "the upper bound", value: ptrTo("60s"), want: 60 * time.Second},
		{name: "below the bound is refused", value: ptrTo("1s"), wantErr: true},
		{name: "above the bound is refused", value: ptrTo("61s"), wantErr: true},
		{name: "zero is refused, there is no off", value: ptrTo("0"), wantErr: true},
		{name: "negative is refused", value: ptrTo("-1s"), wantErr: true},
		{name: "a malformed value is refused, not read as the default", value: ptrTo("eight"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value == nil {
				t.Setenv("AICC_BOT_NO_INPUT_TIMEOUT", "")
				os.Unsetenv("AICC_BOT_NO_INPUT_TIMEOUT")
			} else {
				t.Setenv("AICC_BOT_NO_INPUT_TIMEOUT", *tt.value)
			}
			c, err := Load()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "AICC_BOT_NO_INPUT_TIMEOUT") {
					t.Fatalf("Load() error = %v, want one naming the setting", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if c.BotNoInputTimeout != tt.want {
				t.Errorf("got %s, want %s", c.BotNoInputTimeout, tt.want)
			}
		})
	}
}

// AICC_BOT_SILENCE_LIMIT (#798): unset, 30s or the dead-air timeout plus 22s
// when that is longer; a set value longer than the dead-air timeout plus the
// slowest tool and shorter than the bot's maximum; never off.
func TestBotSilenceLimit(t *testing.T) {
	tests := []struct {
		name    string
		limit   *string
		noInput string
		maxCall string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset is 30s", want: 30 * time.Second},
		{name: "unset follows a longer dead-air timeout", noInput: "25s", want: 47 * time.Second},
		{name: "unset is not held under a short maximum", noInput: "60s", maxCall: "60s", want: 82 * time.Second},
		{name: "empty is unset", limit: ptrTo(""), want: 30 * time.Second},
		{name: "a value", limit: ptrTo("45s"), want: 45 * time.Second},
		{name: "just above the dead-air timeout and a tool", limit: ptrTo("19s"), want: 19 * time.Second},
		{name: "equal to the dead-air timeout and a tool is refused", limit: ptrTo("18s"), wantErr: true},
		{name: "below it is refused", limit: ptrTo("10s"), wantErr: true},
		{name: "a longer dead-air timeout raises the floor", limit: ptrTo("30s"), noInput: "25s", wantErr: true},
		{name: "equal to the bot's maximum is refused", limit: ptrTo("300s"), wantErr: true},
		{name: "above the bot's maximum is refused", limit: ptrTo("400s"), wantErr: true},
		{name: "just below the bot's maximum", limit: ptrTo("299s"), want: 299 * time.Second},
		{name: "a short maximum bounds it", limit: ptrTo("30s"), maxCall: "60s", want: 30 * time.Second},
		{name: "zero is refused, there is no off", limit: ptrTo("0"), wantErr: true},
		{name: "negative is refused", limit: ptrTo("-30s"), wantErr: true},
		{name: "a malformed value is refused, not read as the default", limit: ptrTo("thirty"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.limit == nil {
				t.Setenv("AICC_BOT_SILENCE_LIMIT", "")
				os.Unsetenv("AICC_BOT_SILENCE_LIMIT")
			} else {
				t.Setenv("AICC_BOT_SILENCE_LIMIT", *tt.limit)
			}
			t.Setenv("AICC_BOT_NO_INPUT_TIMEOUT", tt.noInput)
			t.Setenv("AICC_BOT_MAX_CALL_DURATION", tt.maxCall)
			c, err := Load()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "AICC_BOT_SILENCE_LIMIT") {
					t.Fatalf("Load() error = %v, want one naming the setting", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if c.BotSilenceLimit != tt.want {
				t.Errorf("got %s, want %s", c.BotSilenceLimit, tt.want)
			}
		})
	}
}

// The tool allowance the limit must clear is the slowest tool a flow may
// declare.
func TestSilenceToolAllowanceIsTheSlowestTool(t *testing.T) {
	if SilenceToolAllowance != time.Duration(flow.MaxToolTimeoutMs)*time.Millisecond {
		t.Errorf("SilenceToolAllowance = %s, want flow.MaxToolTimeoutMs", SilenceToolAllowance)
	}
}

// The two maximum call durations (#637) follow the dead-air timeout's rules:
// unset is the default, the bounds are inclusive, there is no off, and a
// value outside the range or not a duration stops the application at startup,
// naming the setting.
func TestMaxCallDurations(t *testing.T) {
	type tc struct {
		name    string
		value   *string
		want    time.Duration
		wantErr bool
	}
	settings := []struct {
		key   string
		read  func(Config) time.Duration
		cases []tc
	}{
		{"AICC_BOT_MAX_CALL_DURATION", func(c Config) time.Duration { return c.BotMaxCallDuration }, []tc{
			{name: "unset is 300s", want: 300 * time.Second},
			{name: "empty is unset", value: ptrTo(""), want: 300 * time.Second},
			{name: "a value", value: ptrTo("10m"), want: 10 * time.Minute},
			{name: "the lower bound", value: ptrTo("60s"), want: time.Minute},
			{name: "the upper bound", value: ptrTo("3600s"), want: time.Hour},
			{name: "below the bound is refused", value: ptrTo("59s"), wantErr: true},
			{name: "above the bound is refused", value: ptrTo("3601s"), wantErr: true},
			{name: "zero is refused, there is no off", value: ptrTo("0"), wantErr: true},
			{name: "negative is refused", value: ptrTo("-5m"), wantErr: true},
			{name: "a malformed value is refused, not read as the default", value: ptrTo("300"), wantErr: true},
		}},
		{"AICC_AGENT_MAX_CALL_DURATION", func(c Config) time.Duration { return c.AgentMaxCallDuration }, []tc{
			{name: "unset is 3600s", want: time.Hour},
			{name: "empty is unset", value: ptrTo(""), want: time.Hour},
			{name: "a value", value: ptrTo("2h"), want: 2 * time.Hour},
			{name: "the lower bound", value: ptrTo("60s"), want: time.Minute},
			{name: "the upper bound", value: ptrTo("86400s"), want: 24 * time.Hour},
			{name: "below the bound is refused", value: ptrTo("59s"), wantErr: true},
			{name: "above the bound is refused", value: ptrTo("86401s"), wantErr: true},
			{name: "zero is refused, there is no off", value: ptrTo("0"), wantErr: true},
			{name: "negative is refused", value: ptrTo("-1h"), wantErr: true},
			{name: "a malformed value is refused, not read as the default", value: ptrTo("one hour"), wantErr: true},
		}},
	}
	for _, setting := range settings {
		for _, tt := range setting.cases {
			t.Run(setting.key+"/"+tt.name, func(t *testing.T) {
				if tt.value == nil {
					t.Setenv(setting.key, "")
					os.Unsetenv(setting.key)
				} else {
					t.Setenv(setting.key, *tt.value)
				}
				c, err := Load()
				if tt.wantErr {
					if err == nil || !strings.Contains(err.Error(), setting.key) {
						t.Fatalf("Load() error = %v, want one naming the setting", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("Load() error = %v", err)
				}
				if got := setting.read(c); got != tt.want {
					t.Errorf("got %s, want %s", got, tt.want)
				}
			})
		}
	}
}

// AICC_PROVIDER_DIAL_TIMEOUT (#240): unset is today's 3s, the bounds are
// inclusive, and a value outside them or not a duration stops the application
// at startup, naming the setting.
func TestProviderDialTimeout(t *testing.T) {
	const key = "AICC_PROVIDER_DIAL_TIMEOUT"
	tests := []struct {
		name    string
		value   *string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset is 3s", want: 3 * time.Second},
		{name: "empty is unset", value: ptrTo(""), want: 3 * time.Second},
		{name: "a value", value: ptrTo("6s"), want: 6 * time.Second},
		{name: "the lower bound", value: ptrTo("1s"), want: time.Second},
		{name: "the upper bound", value: ptrTo("15s"), want: 15 * time.Second},
		{name: "below the bound is refused", value: ptrTo("999ms"), wantErr: true},
		{name: "above the bound is refused", value: ptrTo("15001ms"), wantErr: true},
		{name: "zero is refused, there is no off", value: ptrTo("0"), wantErr: true},
		{name: "negative is refused", value: ptrTo("-3s"), wantErr: true},
		{name: "a malformed value is refused, not read as the default", value: ptrTo("6"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value == nil {
				t.Setenv(key, "")
				os.Unsetenv(key)
			} else {
				t.Setenv(key, *tt.value)
			}
			c, err := Load()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("Load() error = %v, want one naming the setting", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if c.ProviderDialTimeout != tt.want {
				t.Errorf("got %s, want %s", c.ProviderDialTimeout, tt.want)
			}
		})
	}
}

// AICC_HTTP_SLOW_REQUEST (#304): unset is 1s, the bounds are inclusive, and
// a value outside them or not a duration stops the application at startup,
// naming the setting and its range. No refusal suggests 0, which is outside
// the range and would only fail the next startup.
func TestHTTPSlowRequest(t *testing.T) {
	const key = "AICC_HTTP_SLOW_REQUEST"
	tests := []struct {
		name    string
		value   *string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset is 1s", want: time.Second},
		{name: "empty is unset", value: ptrTo(""), want: time.Second},
		{name: "a value", value: ptrTo("250ms"), want: 250 * time.Millisecond},
		{name: "the lower bound", value: ptrTo("100ms"), want: 100 * time.Millisecond},
		{name: "the upper bound", value: ptrTo("1m"), want: time.Minute},
		{name: "below the bound is refused", value: ptrTo("99ms"), wantErr: true},
		{name: "above the bound is refused", value: ptrTo("61s"), wantErr: true},
		{name: "zero is refused", value: ptrTo("0"), wantErr: true},
		{name: "a malformed value is refused, not read as the default", value: ptrTo("2"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value == nil {
				t.Setenv(key, "")
				os.Unsetenv(key)
			} else {
				t.Setenv(key, *tt.value)
			}
			c, err := Load()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("Load() error = %v, want one naming the setting", err)
				}
				if msg := err.Error(); strings.Contains(msg, "use 0") ||
					!strings.Contains(msg, MinHTTPSlowRequest.String()) || !strings.Contains(msg, MaxHTTPSlowRequest.String()) {
					t.Errorf("Load() error = %v, want one naming the range %s to %s and not suggesting 0",
						err, MinHTTPSlowRequest, MaxHTTPSlowRequest)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if c.HTTPSlowRequest != tt.want {
				t.Errorf("got %s, want %s", c.HTTPSlowRequest, tt.want)
			}
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestParsePeers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw     string
		want    string // the parsed prefixes, space-separated
		wantErr bool
	}{
		{raw: "", want: ""},
		{raw: " , ", want: ""},
		{raw: "192.168.31.55", want: "192.168.31.55/32"},
		{raw: "10.130.0.0/24,127.0.0.1", want: "10.130.0.0/24 127.0.0.1/32"},
		{raw: " 10.130.0.0/24 , 127.0.0.1 ,", want: "10.130.0.0/24 127.0.0.1/32"},
		// Host bits are dropped, not refused: the network is what was meant.
		{raw: "10.130.0.7/24", want: "10.130.0.0/24"},
		{raw: "::ffff:10.0.0.1", want: "10.0.0.1/32"},
		{raw: "fd00::/8", want: "fd00::/8"},
		{raw: "10.130.0.0/33", wantErr: true},
		{raw: "10.130.0.0/", wantErr: true},
		{raw: "192.168.31.300", wantErr: true},
		{raw: "switch.local", wantErr: true},
		{raw: "10.0.0.1-10.0.0.9", wantErr: true},
		{raw: "fe80::1%en0", wantErr: true},
	}
	for _, tt := range tests {
		prefixes, err := parsePeers(tt.raw)
		if tt.wantErr {
			if err == nil {
				t.Errorf("parsePeers(%q) = %v, want an error", tt.raw, prefixes)
			}
			continue
		}
		if err != nil {
			t.Errorf("parsePeers(%q) error = %v", tt.raw, err)
			continue
		}
		got := make([]string, len(prefixes))
		for i, p := range prefixes {
			got[i] = p.String()
		}
		if strings.Join(got, " ") != tt.want {
			t.Errorf("parsePeers(%q) = %v, want %s", tt.raw, got, tt.want)
		}
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name:    "bad env",
			cfg:     Config{Env: "staging", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour, ExtensionRange: "1000-1999", QueueRange: "7000-7999"},
			wantErr: "AICC_ENV",
		},
		{
			name:    "empty database url",
			cfg:     Config{Env: "dev", DatabaseMaxConns: 1, SessionTTL: time.Hour, ExtensionRange: "1000-1999", QueueRange: "7000-7999"},
			wantErr: "AICC_DATABASE_URL",
		},
		{
			name:    "zero pool",
			cfg:     Config{Env: "dev", DatabaseURL: "x", SessionTTL: time.Hour, ExtensionRange: "1000-1999", QueueRange: "7000-7999"},
			wantErr: "AICC_DATABASE_MAX_CONNS",
		},
		{
			name:    "short session ttl",
			cfg:     Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Second, ExtensionRange: "1000-1999", QueueRange: "7000-7999"},
			wantErr: "AICC_SESSION_TTL",
		},
		{
			name:    "bad seed",
			cfg:     Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour, Seed: "sample", ExtensionRange: "1000-1999", QueueRange: "7000-7999"},
			wantErr: "AICC_SEED",
		},
		{
			name: "bad extension range",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000..1999", QueueRange: "7000-7999"},
			wantErr: "AICC_EXTENSION_RANGE",
		},
		{
			// Refused rather than quietly swapped end for end: an operator who
			// wrote it backwards meant a range, and guessing which one is how
			// phones end up in a pool nobody chose.
			name: "extension range ends before it starts",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1999-1000", QueueRange: "7000-7999"},
			wantErr: "AICC_EXTENSION_RANGE",
		},
		{
			// The seed hashes it for accounts that must pass the same floor
			// auth.CreateUser enforces.
			name: "short seed password",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "short"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			// Characters, as auth counts them (#367): seven Chinese characters
			// are 21 bytes and still too short.
			name: "seed password short in characters, long in bytes",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo",
				SeedPassword: strings.Repeat("话", 7)},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password of eight Chinese characters",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo",
				SeedPassword: strings.Repeat("话", 8)},
		},
		{
			// Only the demo seed reads it, so nothing else is refused over it.
			name: "short seed password without the demo seed",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", SeedPassword: "short"},
		},
		{
			// A list with a typo in it is refused whole: the rest of it would
			// otherwise be enforced without the entry that named the switch.
			name: "bad bot allowed peers",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999",
				BotAllowedPeers: "10.130.0.0/24, 192.168.31.300"},
			wantErr: "AICC_BOT_ALLOWED_PEERS",
		},
		{
			// The same rule for the proxies: one left out would record its
			// own address for every sign-in through it.
			name: "bad trusted proxies",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999",
				TrustedProxies: "127.0.0.1, proxy.local"},
			wantErr: "AICC_TRUSTED_PROXIES",
		},
		{
			// A bare "*" would open the whole public internet to every flow
			// author, which is the opposite of an allowlist.
			name: "tool allowed hosts with a bare wildcard",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999",
				ToolAllowedHosts: "kb.example.com, *"},
			wantErr: "AICC_TOOL_ALLOWED_HOSTS",
		},
		{
			name: "tool allowed hosts",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999",
				ToolAllowedHosts: "kb.example.com, *.example.org:8443, 203.0.113.9"},
		},
		// The switch expands the seed password into an XML attribute. These
		// would break its directory or be cut short on the way there.
		{
			name: "seed password with ampersand",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc&1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with less than",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc<1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with greater than",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc>1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with double quote",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc\"1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with single quote",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc'1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with space",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc 1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with tab",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc\t1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with newline",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc1234\n"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with control",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc\x001234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			name: "seed password with invalid utf-8",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc\xff1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			// The stack gives the switch this value whether or not the demo
			// seed runs, so the characters are checked either way.
			name: "seed password with an ampersand without the demo seed",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", SeedPassword: "aicc&1234"},
			wantErr: "AICC_SEED_PASSWORD",
		},
		{
			// Punctuation XML carries as-is, and non-ASCII letters, are fine.
			name: "seed password with safe punctuation",
			cfg: Config{Env: "dev", DatabaseURL: "x", DatabaseMaxConns: 1, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo",
				SeedPassword: "aicc@123!#$%*+-=?^_~,.;:/|()[]{}密码"},
		},
		{
			name: "valid",
			cfg: Config{Env: "prod", DatabaseURL: "x", DatabaseMaxConns: 4, SessionTTL: time.Hour,
				ExtensionRange: "1000-1999", QueueRange: "7000-7999", Seed: "demo", SeedPassword: "aicc@123"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The fixtures leave the dead-air timeout out; Load always sets it.
			if tt.cfg.OutboundRingTimeout == 0 {
				tt.cfg.OutboundRingTimeout = DefaultOutboundRingTimeout
			}
			if tt.cfg.BotNoInputTimeout == 0 {
				tt.cfg.BotNoInputTimeout = DefaultBotNoInputTimeout
			}
			if tt.cfg.BotMaxCallDuration == 0 {
				tt.cfg.BotMaxCallDuration = DefaultBotMaxCallDuration
			}
			if tt.cfg.BotSilenceLimit == 0 {
				tt.cfg.BotSilenceLimit = DefaultBotSilenceLimit
			}
			if tt.cfg.AgentMaxCallDuration == 0 {
				tt.cfg.AgentMaxCallDuration = DefaultAgentMaxCallDuration
			}
			if tt.cfg.ProviderDialTimeout == 0 {
				tt.cfg.ProviderDialTimeout = DefaultProviderDialTimeout
			}
			if tt.cfg.HTTPSlowRequest == 0 {
				tt.cfg.HTTPSlowRequest = DefaultHTTPSlowRequest
			}
			if tt.cfg.BotMaxCalls == 0 {
				tt.cfg.BotMaxCalls = 220
			}
			if tt.cfg.TrunkBreakerCount == 0 {
				tt.cfg.TrunkBreakerCount = DefaultTrunkBreakerCount
			}
			if tt.cfg.CarrierRefusalBreakerCount == 0 {
				tt.cfg.CarrierRefusalBreakerCount = DefaultCarrierRefusalBreakerCount
			}
			if tt.cfg.ProviderBreakerCount == 0 {
				tt.cfg.ProviderBreakerCount = DefaultProviderBreakerCount
			}
			if tt.cfg.OutboundMaxRinging == 0 {
				tt.cfg.OutboundMaxRinging = DefaultOutboundMaxRinging
			}
			if tt.cfg.OverflowStopRate == 0 {
				tt.cfg.OverflowTightenRate, tt.cfg.OverflowStopRate = DefaultOverflowTightenRate, DefaultOverflowStopRate
			}
			err := tt.cfg.validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

// Post-call transcription is off unless asked for, and asking for it without
// an endpoint that can work is a startup error, not a queue that never drains.
func TestPostCallTranscribeConfig(t *testing.T) {
	t.Setenv("AICC_ENV", "dev")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if c.IsPostCallTranscribeEnabled {
		t.Error("post-call transcription is on by default")
	}
	if c.PostCallTranscribeModel != "qwen-audio-3.1-asr-flash" || c.PostCallTranscribeMinSec != 10 ||
		c.PostCallTranscribeMaxSec != 3600 || c.PostCallTranscribeDailyMaxMin != 600 ||
		c.PostCallTranscribeConcurrency != 2 || c.PostCallTranscribeMaxAttempts != 3 {
		t.Errorf("defaults = %+v, want the ones .env.example documents", c)
	}

	t.Setenv("AICC_POSTCALL_TRANSCRIBE_ENABLED", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AICC_POSTCALL_TRANSCRIBE_ENDPOINT") {
		t.Errorf("enabled with no endpoint: %v", err)
	}
	t.Setenv("AICC_POSTCALL_TRANSCRIBE_ENDPOINT", "wss://w.example/api-ws/v1/inference")
	if _, err := Load(); err == nil {
		t.Error("the WebSocket endpoint was accepted")
	}
	t.Setenv("AICC_POSTCALL_TRANSCRIBE_ENDPOINT", "https://w.example/api/v1/services/aigc/multimodal-generation/generation")
	if _, err := Load(); err != nil {
		t.Errorf("a valid configuration was refused: %v", err)
	}
	t.Setenv("AICC_POSTCALL_TRANSCRIBE_MIN_SEC", "100")
	t.Setenv("AICC_POSTCALL_TRANSCRIBE_MAX_SEC", "50")
	if _, err := Load(); err == nil {
		t.Error("a maximum below the minimum was accepted")
	}
}

func TestTheTextModelIsOffByDefaultAndChecksItsSettings(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TextLLMEndpoint != "" || c.TextLLMModel != "" || c.TextLLMTimeout != 20*time.Second ||
		c.TextLLMContextChars != 24000 || !c.IsWrapUpDraftEnabled || !c.IsLeadJudgeEnabled {
		t.Errorf("defaults = %+v, want the ones .env.example documents", c)
	}

	t.Setenv("AICC_TEXT_LLM_ENDPOINT", "https://dashscope.aliyuncs.com/compatible-mode/v1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AICC_TEXT_LLM_MODEL") {
		t.Errorf("an endpoint with no model: %v", err)
	}
	t.Setenv("AICC_TEXT_LLM_MODEL", "qwen-plus")
	if _, err := Load(); err != nil {
		t.Errorf("a valid configuration was refused: %v", err)
	}
	t.Setenv("AICC_TEXT_LLM_ENDPOINT", "dashscope.aliyuncs.com")
	if _, err := Load(); err == nil {
		t.Error("an endpoint without a scheme was accepted")
	}
	t.Setenv("AICC_TEXT_LLM_ENDPOINT", "https://x.example/v1")
	t.Setenv("AICC_TEXT_LLM_CONTEXT_CHARS", "100")
	if _, err := Load(); err == nil {
		t.Error("a budget smaller than the instructions was accepted")
	}
}

func TestTheEchoDumpDirectoryIsOffByDefaultAndMustBeAbsolute(t *testing.T) {
	t.Setenv("AICC_BOT_ECHO_DUMP_DIR", "")
	c, err := Load()
	if err != nil || c.BotEchoDumpDir != "" {
		t.Fatalf("default: dir %q, err %v", c.BotEchoDumpDir, err)
	}

	t.Setenv("AICC_BOT_ECHO_DUMP_DIR", "/var/tmp/aicc-echo")
	if c, err = Load(); err != nil || c.BotEchoDumpDir != "/var/tmp/aicc-echo" {
		t.Fatalf("absolute: dir %q, err %v", c.BotEchoDumpDir, err)
	}

	t.Setenv("AICC_BOT_ECHO_DUMP_DIR", "dumps")
	if _, err = Load(); err == nil || !strings.Contains(err.Error(), "AICC_BOT_ECHO_DUMP_DIR") {
		t.Fatalf("relative: err %v, want one naming the setting", err)
	}
}

func TestEchoSuppressionIsOffByDefault(t *testing.T) {
	t.Setenv("AICC_BOT_ECHO_SUPPRESS", "")
	c, err := Load()
	if err != nil || c.IsBotEchoSuppressionEnabled {
		t.Fatalf("default: on %v, err %v", c.IsBotEchoSuppressionEnabled, err)
	}
	t.Setenv("AICC_BOT_ECHO_SUPPRESS", "true")
	if c, err = Load(); err != nil || !c.IsBotEchoSuppressionEnabled {
		t.Fatalf("true: on %v, err %v", c.IsBotEchoSuppressionEnabled, err)
	}
	// Like every boolean setting here, a value that does not parse is the
	// default.
	t.Setenv("AICC_BOT_ECHO_SUPPRESS", "maybe")
	if c, err = Load(); err != nil || c.IsBotEchoSuppressionEnabled {
		t.Fatalf("unparsable: on %v, err %v", c.IsBotEchoSuppressionEnabled, err)
	}
}

// AICC_TRUSTED_PROXIES is off unless set, is listed in the registry with its
// empty default, and reads the same list form as AICC_BOT_ALLOWED_PEERS.
func TestTrustedProxies(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if prefixes, err := c.TrustedProxyPrefixes(); err != nil || len(prefixes) != 0 {
		t.Errorf("default TrustedProxyPrefixes() = %v, %v, want none", prefixes, err)
	}
	raw, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\n#AICC_TRUSTED_PROXIES=\n") {
		t.Error(".env.example does not list AICC_TRUSTED_PROXIES= with its empty default")
	}

	t.Setenv("AICC_TRUSTED_PROXIES", "127.0.0.1, 10.130.0.0/24")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	prefixes, err := c.TrustedProxyPrefixes()
	if err != nil || len(prefixes) != 2 || prefixes[0].String() != "127.0.0.1/32" || prefixes[1].String() != "10.130.0.0/24" {
		t.Errorf("TrustedProxyPrefixes() = %v, %v, want [127.0.0.1/32 10.130.0.0/24]", prefixes, err)
	}

	t.Setenv("AICC_TRUSTED_PROXIES", "127.0.0.1, proxy.local")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AICC_TRUSTED_PROXIES") {
		t.Errorf("a list that does not parse: %v", err)
	}
}
