// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package natsclient

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
)

func TestConnect(t *testing.T) {
	t.Parallel()

	opts := natstest.DefaultTestOptions
	opts.Port = -1
	srv := natstest.RunServer(&opts)
	t.Cleanup(srv.Shutdown)

	conn, err := Connect(context.Background(), Params{Endpoint: srv.ClientURL()})
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, -1, conn.Opts.MaxReconnect, "the connection must never give up reconnecting")

	sub, err := conn.SubscribeSync("subject")
	require.NoError(t, err)
	require.NoError(t, conn.Publish("subject", []byte("payload")))
	require.NoError(t, conn.Flush())

	msg, err := sub.NextMsg(2 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, "payload", string(msg.Data))
}

func TestConnect_BadEndpoint(t *testing.T) {
	t.Parallel()

	host := &statusHost{}
	_, err := Connect(context.Background(), Params{Endpoint: "nats://127.0.0.1:1", Host: host})
	assert.Error(t, err)
	assert.Empty(t, host.statuses(), "a failed first connect is reported by Start, not as status")
}

// TestConnectReportsStatus verifies that a lost connection is reported as a
// recoverable error, a reconnect as OK, and an intentional close not at all.
func TestConnectReportsStatus(t *testing.T) {
	t.Parallel()

	srv, opts := runRestartableServer(t)
	host := &statusHost{}

	conn, err := Connect(context.Background(), Params{Endpoint: srv.ClientURL(), Host: host})
	require.NoError(t, err)
	assert.Empty(t, host.statuses())

	srv.Shutdown()
	require.Eventually(t, func() bool {
		e := host.last()
		return e != nil && e.Status() == componentstatus.StatusRecoverableError
	}, 5*time.Second, 10*time.Millisecond)

	srv = natstest.RunServer(&opts)
	defer srv.Shutdown()
	require.Eventually(t, func() bool {
		e := host.last()
		return e != nil && e.Status() == componentstatus.StatusOK
	}, 10*time.Second, 10*time.Millisecond)

	reported := len(host.statuses())
	conn.Close()
	require.Eventually(t, conn.IsClosed, 5*time.Second, 10*time.Millisecond)
	// Close callbacks run asynchronously; give them time to (not) report.
	time.Sleep(100 * time.Millisecond)
	assert.Len(t, host.statuses(), reported, "an intentional close must not report status")
}

// TestConnectReportsPermanentWhenGivingUp verifies that a connection nats.go
// closes for good, here after the server rejects the credentials twice, is
// reported as a permanent error rather than going silent.
func TestConnectReportsPermanentWhenGivingUp(t *testing.T) {
	t.Parallel()

	srv, opts := runRestartableServer(t)
	host := &statusHost{}

	conn, err := Connect(context.Background(), Params{Endpoint: srv.ClientURL(), Host: host})
	require.NoError(t, err)
	defer conn.Close()

	// Come back requiring credentials the client does not have.
	srv.Shutdown()
	opts.Username, opts.Password = "otel", "s3cret"
	srv = natstest.RunServer(&opts)
	defer srv.Shutdown()

	require.Eventually(t, func() bool {
		e := host.last()
		return e != nil && e.Status() == componentstatus.StatusPermanentError
	}, 20*time.Second, 50*time.Millisecond)
	assert.ErrorIs(t, host.last().Err(), nats.ErrAuthorization)
}

// statusHost is a component.Host that records the reported status events.
type statusHost struct {
	mu     sync.Mutex
	events []*componentstatus.Event
}

func (*statusHost) GetExtensions() map[component.ID]component.Component { return nil }

func (h *statusHost) Report(e *componentstatus.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, e)
}

func (h *statusHost) statuses() []componentstatus.Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]componentstatus.Status, len(h.events))
	for i, e := range h.events {
		out[i] = e.Status()
	}
	return out
}

func (h *statusHost) last() *componentstatus.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.events) == 0 {
		return nil
	}
	return h.events[len(h.events)-1]
}

// runRestartableServer starts a server on a random port and returns its
// options with that port fixed, so it can be restarted on the same address.
func runRestartableServer(t *testing.T) (*server.Server, server.Options) {
	t.Helper()
	opts := natstest.DefaultTestOptions
	opts.Port = -1 // random free port
	srv := natstest.RunServer(&opts)
	opts.Port = srv.Addr().(*net.TCPAddr).Port
	return srv, opts
}

func TestAuthConfigValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		auth    AuthConfig
		wantErr string
	}{
		{
			name: "complete token",
			auth: AuthConfig{Token: &TokenConfig{Token: "token"}},
		},
		{
			name:    "incomplete user",
			auth:    AuthConfig{User: &UserConfig{Username: "user"}},
			wantErr: "incomplete username/password auth configuration",
		},
		{
			name: "nkey configured more than once",
			auth: AuthConfig{
				Nkey:    &NkeyConfig{PublicKey: "pk", Seed: []byte("seed")},
				NkeyJWT: &NkeyJWTConfig{JWT: "jwt", Seed: []byte("seed")},
			},
			wantErr: "NKey auth configured more than once",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.auth.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}
