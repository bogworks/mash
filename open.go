package mash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/bogworks/mash/internal/config"
	"github.com/bogworks/mash/internal/echo"
	"github.com/bogworks/mash/internal/endpoint"
	"github.com/bogworks/mash/internal/natsauth"
	"github.com/bogworks/mash/internal/sap"
	"github.com/bogworks/mash/internal/sapsdk/discovery"
	"github.com/bogworks/mash/internal/store"
)

// lookup is the environment without MASH_LAUNCH_TOKEN, which names the launch of an agent; a program is not one.
func lookup(k string) (string, bool) {
	if k == "MASH_LAUNCH_TOKEN" {
		return "", false
	}
	return os.LookupEnv(k)
}

func optionsFromEnv() (Options, error) {
	home := config.HomeDir(os.Getenv)
	if se := config.CheckSkipEncryption(lookup, home); se != nil {
		return Options{}, apiErr(se)
	}
	var warnings []string
	cfg, err := config.LoadWarnTo(lookup, home, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	var several *config.SeveralEndpointsError
	switch {
	case errors.As(err, &several):
		return Options{}, apiErr(fmt.Errorf("%w; set MASH_ENDPOINT to one of them", err))
	case err != nil:
		return Options{}, apiErr(err)
	case cfg.Inert():
		return Options{}, errors.New("mash: no endpoint is named or installed: set MASH_ENDPOINT to owner.group.name")
	}
	id, err := cfg.Identity()
	if err != nil {
		return Options{}, apiErr(err)
	}
	var servers []string
	if cfg.URL != "" {
		servers = strings.Split(cfg.URL, ",")
	}
	return Options{Address: id.String(), Servers: servers, Credentials: cfg.Creds,
		CA: cfg.TLSCA, Cert: cfg.TLSCert, Key: cfg.TLSKey,
		DangerouslySkipEncryption: cfg.SkipEncryption, nameRule: cfg.NameRule,
		openTimeout: cfg.OpenTimeout, callTimeout: cfg.CallTimeout,
		configWarnings: warnings}, nil
}

// config checks o and is the configuration that the core opens it with. It has no state directory: the package writes
// nothing to disk.
func (o Options) config() (config.Config, error) {
	var none config.Config
	if o.Address == "" {
		return none, errors.New("mash: Options.Address is required: set it to owner.group.name, such as alice.dev.design")
	}
	id, err := sap.ParseAddress(o.Address)
	if err != nil {
		if !echo.OK(o.Address) { // the parser quotes what it rejects
			return none, errors.New("mash: Options.Address is not an endpoint address: write owner.group.name " +
				"(the value is not shown)")
		}
		return none, fmt.Errorf("mash: Options.Address: %w", err)
	}
	if len(o.Servers) == 0 {
		return none, errors.New("mash: Options.Servers is required: " +
			"give a server address such as tls://nats.example.com:4222")
	}
	servers := slices.Clone(o.Servers)
	for i, s := range servers {
		if servers[i] = strings.TrimSpace(s); servers[i] == "" {
			return none, fmt.Errorf("mash: Options.Servers[%d] is empty", i)
		}
		if strings.Contains(s, ",") {
			return none, fmt.Errorf("mash: Options.Servers[%d] has a comma: give each server as an element of its own", i)
		}
	}
	url := strings.Join(servers, ",")
	if _, _, err := natsauth.RequireTLSAsMash(url, o.DangerouslySkipEncryption); err != nil {
		return none, serversError(err)
	}
	if o.Credentials == "" {
		return none, errors.New("mash: Options.Credentials is required: the path of the endpoint's credentials file")
	}
	if (o.Cert == "") != (o.Key == "") {
		return none, errors.New("mash: Options.Cert and Options.Key: set both or neither")
	}
	return config.Config{URL: url, Owner: id.Owner, Group: id.Group, Name: id.Instance, Creds: o.Credentials,
		TLSCA: o.CA, TLSCert: o.Cert, TLSKey: o.Key, SkipEncryption: o.DangerouslySkipEncryption, NameRule: o.nameRule,
		SettleMS: 100, BatchMsgs: 10, BatchBytes: 16384, IdleWake: 45 * time.Second, RelayWindow: config.DefaultRelayWindow,
		OpenTimeout: cmp.Or(o.openTimeout, config.DefaultOpenTimeout),
		CallTimeout: cmp.Or(o.callTimeout, config.DefaultCallTimeout),
		WakeCount:   config.DefaultWakeCount, WakeAge: config.DefaultWakeAge, WakeAgeText: config.DefaultWakeAgeText,
		Limits: store.DefaultLimits()}, nil
}

// serversError words the core's refusal of a server list for a caller of this package: it points at the field, not at
// an environment variable. The address in it is the core's shown form, which holds no password.
func serversError(err error) error {
	const fix = "use a tls:// or wss:// address, or set Options.DangerouslySkipEncryption to allow plain text"
	var plain *natsauth.NotEncryptedError
	var bad *natsauth.BadServerError
	var unnamed *natsauth.PlainRefusalError
	address := ""
	switch {
	case errors.As(err, &plain):
		address = plain.Address
	case errors.As(err, &bad):
		address = bad.Address
	case errors.As(err, &unnamed):
	default:
		return errors.New("mash: Options.Servers: an address has a scheme that is not supported: " + fix)
	}
	if address == "" {
		return errors.New("mash: Options.Servers: an address is not one with TLS " +
			"(it is not named: it may hold a password): " + fix)
	}
	return fmt.Errorf("mash: Options.Servers: %q is not an address with TLS: %s", address, fix)
}

// coreLog is o.Log as a logger the core writes to, at level; with no Log it writes nowhere.
func (o Options) coreLog(level slog.Level) *log.Logger {
	if o.Log == nil {
		return log.New(io.Discard, "", 0)
	}
	return slog.NewLogLogger(o.Log.With("endpoint", o.Address).Handler(), level)
}

func open(ctx context.Context, o Options) (*Endpoint, error) {
	cfg, err := o.config()
	if err != nil {
		return nil, err
	}
	// Only now is o.Address, which each record carries, known to be an address and no secret.
	for _, w := range o.configWarnings {
		o.coreLog(slog.LevelWarn).Print(w)
	}
	// The core reports every unusable creds file as text; reading it here first tells these failures from the others.
	raw, err := config.ReadCredsFile(cfg.Creds)
	if err == nil {
		_, err = sap.IdentityFromCredsAt(cfg.Creds, raw) // also that the JWT and the seed belong together
	}
	if err != nil {
		return nil, apiErr(&credsFileError{err})
	}
	octx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		octx, cancel = context.WithTimeout(ctx, cfg.OpenTimeout)
		defer cancel()
	}
	// A version stamped into the binary at its build stays. Otherwise the module's is given to this endpoint alone.
	var version, commit string
	if endpoint.CurrentVersion() == endpoint.DevVersion {
		bi, _ := debug.ReadBuildInfo()
		version, commit = moduleBuild(bi)
	}
	ep, err := endpoint.OpenClientWith(octx, cfg,
		endpoint.ClientOptions{IgnoreAuthErrorAbort: true, EndDiscoveryWithContext: true, Log: o.coreLog(slog.LevelWarn),
			RoutineLog: o.coreLog(slog.LevelInfo), NoRecords: true,
			// Always: Who and Ask count the answers that the mash command counts.
			VerifyDiscovery: discovery.VerifyView, Version: version, Commit: commit})
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, apiErr(context.Canceled)
		}
		// The dial has the same time limit as the context and can report it first, as an i/o timeout.
		if dl, _ := octx.Deadline(); !time.Now().Before(dl) && !errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w (%w)", err, context.DeadlineExceeded)
		}
		// A server that let the client in has not refused it, whatever failed afterwards.
		var unconnected *endpoint.ConnectError
		if len(o.Servers) > 1 && errors.As(err, &unconnected) {
			return nil, severalServers(apiErr(err))
		}
		return nil, apiErr(err)
	}
	return wrap(ep, cfg), nil
}

// wrap is the handle on an opened core endpoint.
func wrap(ep *endpoint.Endpoint, cfg config.Config) *Endpoint {
	life, endLife := context.WithCancel(context.Background())
	return &Endpoint{ep: ep, owner: cfg.Owner, callTimeout: cfg.CallTimeout, whoTurn: make(chan struct{}, 1),
		life: life, endLife: endLife, holdTurn: make(chan struct{}, 1),
		prompts: promptQueue{wake: make(chan struct{}, 1)}}
}
