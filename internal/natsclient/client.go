// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package natsclient // import "github.com/synadia-io/opentelemetry-collector-nats/internal/natsclient"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/config/configtls"
	"go.uber.org/multierr"
	"go.uber.org/zap"
)

// Params holds the settings needed to open a NATS connection.
type Params struct {
	// Endpoint is the NATS server URL.
	Endpoint string
	// Pedantic enables/disables NATS pedantic mode.
	Pedantic bool
	// TLS holds the TLS configuration for the NATS client.
	TLS configtls.ClientConfig
	// Auth holds the NATS authentication configuration.
	Auth AuthConfig
	// Host receives the connection state as component status. Optional.
	Host component.Host
	// Logger records connection lifecycle events. Optional.
	Logger *zap.Logger
}

// Conn is a NATS connection that reports its health as component status.
type Conn struct {
	*nats.Conn
	// closing is set by Close so the lifecycle callbacks can tell an
	// intentional close from a connection that was lost.
	closing atomic.Bool
}

// Close closes the connection without reporting it as a failure.
func (c *Conn) Close() {
	c.closing.Store(true)
	c.Conn.Close()
}

// Connect opens a NATS connection using the given params. Connection lifecycle
// events are logged and reported as component status: recoverable while
// reconnecting, OK once reconnected, and permanent if the connection is closed
// for good.
func Connect(ctx context.Context, p Params) (*Conn, error) {
	var errs error
	options := nats.GetDefaultOptions()
	options.Url = p.Endpoint
	options.Pedantic = p.Pedantic
	// Reconnect indefinitely: the nats.go default gives up after 60 attempts
	// (~2 minutes), after which the connection stays closed until a restart.
	options.MaxReconnect = -1
	logger := p.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	c := &Conn{}
	setConnHandlers(&options, c, p.Host, logger)
	errs = multierr.Append(errs, setTLSOption(&options, ctx, &p.TLS))
	errs = multierr.Append(errs, setAuthOption(&options, &p.Auth))
	if errs != nil {
		return nil, errs
	}

	nc, err := options.Connect()
	if err != nil {
		return nil, err
	}
	c.Conn = nc
	return c, nil
}

// setConnHandlers logs NATS connection lifecycle events and reports them as
// component status, so a lost connection is visible to health checks.
func setConnHandlers(options *nats.Options, c *Conn, host component.Host, logger *zap.Logger) {
	options.DisconnectedErrCB = func(_ *nats.Conn, err error) {
		// A clean Close() also invokes this callback with a nil error; only an
		// unexpected disconnect carries one.
		if err == nil {
			logger.Info("NATS disconnected")
			return
		}
		logger.Warn("NATS disconnected", zap.Error(err))
		if !c.closing.Load() {
			componentstatus.ReportStatus(host, componentstatus.NewRecoverableErrorEvent(
				fmt.Errorf("NATS disconnected, reconnecting: %w", err),
			))
		}
	}
	options.ReconnectedCB = func(nc *nats.Conn) {
		logger.Info("NATS reconnected", zap.String("url", nc.ConnectedUrl()))
		if !c.closing.Load() {
			componentstatus.ReportStatus(host, componentstatus.NewEvent(componentstatus.StatusOK))
		}
	}
	options.ClosedCB = func(nc *nats.Conn) {
		if c.closing.Load() {
			logger.Info("NATS connection closed")
			return
		}
		// Not closed by us: nats.go gave up, e.g. after the server rejected the
		// same credentials twice in a row. Retrying would not help.
		err := nc.LastError()
		if err == nil {
			err = errors.New("closed by the client library")
		}
		logger.Error("NATS connection closed and will not reconnect", zap.Error(err))
		componentstatus.ReportStatus(host, componentstatus.NewPermanentErrorEvent(
			fmt.Errorf("NATS connection closed and will not reconnect: %w", err),
		))
	}
}

func setTLSOption(options *nats.Options, ctx context.Context, cfg *configtls.ClientConfig) error {
	tlsConfig, err := cfg.LoadTLSConfig(ctx)
	if err != nil {
		return err
	}
	options.TLSConfig = tlsConfig
	return nil
}

func setTokenOption(options *nats.Options, cfg *TokenConfig) {
	options.Token = cfg.Token
}

func setUserOption(options *nats.Options, cfg *UserConfig) {
	options.User = cfg.Username
	options.Password = cfg.Password
}

func setNkeyOption(options *nats.Options, cfg *NkeyConfig) error {
	keyPair, err := nkeys.FromSeed(cfg.Seed)
	if err != nil {
		return err
	}

	options.Nkey = cfg.PublicKey
	options.SignatureCB = keyPair.Sign
	return nil
}

func setNkeyJWTOption(options *nats.Options, cfg *NkeyJWTConfig) error {
	keyPair, err := nkeys.FromSeed(cfg.Seed)
	if err != nil {
		return err
	}

	options.UserJWT = func() (string, error) {
		return cfg.JWT, nil
	}
	options.SignatureCB = keyPair.Sign
	return nil
}

func setNkeyUserFileOption(options *nats.Options, cfg *NkeyUserFileConfig) error {
	var errs error
	userConfig, err := os.ReadFile(cfg.UserFilePath)
	errs = multierr.Append(errs, err)
	userJWT, err := jwt.ParseDecoratedJWT(userConfig)
	errs = multierr.Append(errs, err)
	keyPair, err := jwt.ParseDecoratedNKey(userConfig)
	errs = multierr.Append(errs, err)
	if errs != nil {
		return errs
	}

	options.UserJWT = func() (string, error) {
		return userJWT, nil
	}
	options.SignatureCB = keyPair.Sign
	return nil
}

func setAuthOption(options *nats.Options, cfg *AuthConfig) error {
	var errs error
	if cfg.User != nil {
		setUserOption(options, cfg.User)
	}
	if cfg.Token != nil {
		setTokenOption(options, cfg.Token)
	}
	if cfg.Nkey != nil {
		errs = multierr.Append(errs, setNkeyOption(options, cfg.Nkey))
	}
	if cfg.NkeyJWT != nil {
		errs = multierr.Append(errs, setNkeyJWTOption(options, cfg.NkeyJWT))
	}
	if cfg.NkeyUserFile != nil {
		errs = multierr.Append(errs, setNkeyUserFileOption(options, cfg.NkeyUserFile))
	}
	return errs
}
