package conduit

import (
	"context"
	"errors"
	"testing"
	"time"

	"conduit/internal/aws"
	"conduit/internal/config"
	"conduit/internal/socat"
	"github.com/stretchr/testify/assert"
)

type fakeSessionClient struct{}

func (fakeSessionClient) StartSession(context.Context, aws.SessionParams) (*aws.Session, error) {
	return nil, nil
}

func (fakeSessionClient) PluginArgs(*aws.Session) []string { return nil }

func TestLineLogWriter(t *testing.T) {
	var lines []string
	writer := newLineLogWriter(func(line string) {
		lines = append(lines, line)
	})

	_, err := writer.Write([]byte("Starting session\nPort 3306"))
	assert.NoError(t, err)
	_, err = writer.Write([]byte(" opened\n\nWaiting for connections..."))
	assert.NoError(t, err)
	writer.Flush()

	want := []string{
		"Starting session",
		"Port 3306 opened",
		"Waiting for connections...",
	}
	assert.Equal(t, want, lines)
}

func TestNormalPluginLogLine(t *testing.T) {
	tests := []struct {
		line string
		want string
	}{
		{line: "Waiting for connections...", want: "Waiting for connections..."},
		{line: "Connection accepted for session [user@example.com-session]", want: "Connection accepted"},
		{line: "api error AccessDeniedException", want: "api error AccessDeniedException"},
		{line: "connection failed", want: "connection failed"},
		{line: "Starting session with SessionId: user@example.com-session", want: ""},
	}

	for _, test := range tests {
		assert.Equal(t, test.want, normalPluginLogLine(test.line), test.line)
	}
}

func TestRunWithInjectedDependencies(t *testing.T) {
	deps := dependencies{
		newClient: func(_ context.Context, profile, region string) (sessionClient, error) {
			assert.Equal(t, "test-profile", profile)
			assert.Equal(t, "test-region", region)
			return fakeSessionClient{}, nil
		},
		ensureSSOLogin: func(_ context.Context, profile, region string, openURL func(string) error) error {
			assert.Equal(t, "test-profile", profile)
			assert.Equal(t, "test-region", region)
			return openURL("https://example.com/device")
		},
		openURL: func(url, chromeProfile string) error {
			assert.Equal(t, "https://example.com/device", url)
			assert.Equal(t, "Profile 1", chromeProfile)
			return nil
		},
		browserAvailable: func() bool { return true },
		runSession: func(_ context.Context, _ sessionClient, params aws.SessionParams, _ config.Config) error {
			assert.Equal(t, "i-test", params.Target)
			bastionPort, err := socat.ListenPort("database.internal", "3307")
			assert.NoError(t, err)
			assert.Equal(t, []string{bastionPort}, params.Parameters["portNumber"])
			return errors.New("plugin exited")
		},
		ensureSocat: func(_ context.Context, _ sessionClient, target, host, port string) error {
			assert.Equal(t, "i-test", target)
			assert.Equal(t, "database.internal", host)
			assert.Equal(t, "3307", port)
			return nil
		},
		stopSocat: func(context.Context, sessionClient, string, string, string) error { return nil },
		wait: func(context.Context, time.Duration) error {
			assert.Fail(t, "wait called with reconnect disabled")
			return nil
		},
	}

	err := runWithContext(context.Background(), config.Config{
		Profile:       "test-profile",
		Region:        "test-region",
		Target:        "i-test",
		Document:      "AWS-StartPortForwardingSession",
		LocalPort:     "3306",
		RemotePort:    "3307",
		Host:          "database.internal",
		ChromeProfile: "Profile 1",
		Reconnect:     false,
	}, deps)
	assert.NoError(t, err)
}

func TestRunEnsuresSocatBeforeForwarding(t *testing.T) {
	var ensured bool
	deps := dependencies{
		newClient: func(context.Context, string, string) (sessionClient, error) {
			return fakeSessionClient{}, nil
		},
		ensureSSOLogin:   func(context.Context, string, string, func(string) error) error { return nil },
		openURL:          func(string, string) error { return nil },
		browserAvailable: func() bool { return true },
		ensureSocat: func(_ context.Context, _ sessionClient, target, host, port string) error {
			ensured = true
			assert.Equal(t, "i-bastion", target)
			assert.Equal(t, "database.internal", host)
			assert.Equal(t, "3306", port)
			return nil
		},
		stopSocat: func(_ context.Context, _ sessionClient, target, host, port string) error {
			assert.Equal(t, "i-bastion", target)
			assert.Equal(t, "database.internal", host)
			assert.Equal(t, "3306", port)
			return nil
		},
		runSession: func(context.Context, sessionClient, aws.SessionParams, config.Config) error { return nil },
		wait:       func(context.Context, time.Duration) error { return nil },
	}

	err := runWithContext(context.Background(), config.Config{
		Target: "i-bastion", LocalPort: "3306", RemotePort: "3306", Host: "database.internal", Reconnect: false,
	}, deps)

	assert.NoError(t, err)
	assert.True(t, ensured)
}

func TestRunSkipsBrowserWhenUnavailable(t *testing.T) {
	tests := []struct {
		name      string
		available bool
		noBrowser bool
	}{
		{name: "headless", available: false},
		{name: "no-browser flag", available: true, noBrowser: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps := dependencies{
				newClient: func(context.Context, string, string) (sessionClient, error) {
					return fakeSessionClient{}, nil
				},
				ensureSSOLogin: func(_ context.Context, _, _ string, openURL func(string) error) error {
					assert.Nil(t, openURL)
					return nil
				},
				openURL: func(string, string) error {
					assert.Fail(t, "openURL called without a browser")
					return nil
				},
				browserAvailable: func() bool { return test.available },
				ensureSocat:      func(context.Context, sessionClient, string, string, string) error { return nil },
				stopSocat:        func(context.Context, sessionClient, string, string, string) error { return nil },
				runSession:       func(context.Context, sessionClient, aws.SessionParams, config.Config) error { return nil },
				wait:             func(context.Context, time.Duration) error { return nil },
			}

			err := runWithContext(context.Background(), config.Config{
				Target: "i-bastion", LocalPort: "3306", RemotePort: "3306", Host: "database.internal",
				ChromeProfile: "Profile 1", NoBrowser: test.noBrowser,
			}, deps)
			assert.NoError(t, err)
		})
	}
}

func TestRunWithoutSSORefresh(t *testing.T) {
	sessions := 0
	cfg := config.Defaults()
	cfg.NoSSORefresh = true
	cfg.NoBrowser = true
	cfg.Host = "database.internal"
	cfg.RemotePort = "3306"
	deps := dependencies{
		newClient: func(context.Context, string, string) (sessionClient, error) { return fakeSessionClient{}, nil },
		ensureSSOLogin: func(context.Context, string, string, func(string) error) error {
			t.Fatal("SSO login must not run")
			return nil
		},
		ensureSocat: func(context.Context, sessionClient, string, string, string) error { return nil },
		stopSocat:   func(context.Context, sessionClient, string, string, string) error { return nil },
		runSession:  func(context.Context, sessionClient, aws.SessionParams, config.Config) error { sessions++; return nil },
		wait:        func(context.Context, time.Duration) error { return context.Canceled },
	}
	assert.NoError(t, runWithContext(context.Background(), cfg, deps))
	assert.Equal(t, 1, sessions)
}
