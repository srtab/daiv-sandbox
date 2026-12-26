package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/srtab/daiv-sandbox/internal/dialer"
	"github.com/srtab/daiv-sandbox/internal/driver"
)

type DialerSupervisor struct {
	d     driver.Driver
	spec  driver.DialerSpec
	flags []string
}

func NewDialerSupervisor(d driver.Driver, spec driver.DialerSpec, flags ...string) *DialerSupervisor {
	return &DialerSupervisor{d: d, spec: spec, flags: flags}
}

func (s *DialerSupervisor) Open(ctx context.Context) (io.ReadWriteCloser, error) {
	id, err := s.d.EnsureDialer(ctx, s.spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", dialer.ErrUnavailable, err)
	}
	rw, err := s.d.AttachDialer(ctx, id, s.flags)
	if err == nil {
		return rw, nil
	}
	slog.Warn("egress dialer will not attach; replacing it", "container", id[:min(12, len(id))], "error", err)
	if err := s.d.RemoveDialer(ctx, id); err != nil && !errors.Is(err, driver.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", dialer.ErrUnavailable, err)
	}
	if id, err = s.d.EnsureDialer(ctx, s.spec); err == nil {
		rw, err = s.d.AttachDialer(ctx, id, s.flags)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", dialer.ErrUnavailable, err)
	}
	return rw, nil
}

// StartDialer returns nil when egress is off; otherwise it opens one link, so sandboxd never serves with a broken dialer.
func StartDialer(ctx context.Context, d driver.Driver, cfg Config, selfID string) (*DialerSupervisor, error) {
	if cfg.CACertFile == "" {
		return nil, nil
	}
	image := cfg.DialerImage
	if image == "" {
		if selfID == "" {
			return nil, errors.New("DAIV_SANDBOX_DIALER_IMAGE is required when sandboxd runs outside a container with egress configured")
		}
		var err error
		if image, err = d.SelfImage(ctx, selfID); err != nil {
			return nil, fmt.Errorf("egress dialer image: set DAIV_SANDBOX_DIALER_IMAGE when sandboxd's own container "+
				"is not on the Docker daemon it controls: %w", err)
		}
	}
	if selfID != "" {
		warnSharedNetwork(ctx, d, selfID, cfg.EgressNetwork)
	}
	hostNets, err := d.HostNetworks(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("egress dialer: listing the host's own addresses, which sessions must not reach: %w", err)
	}
	filter := dialer.Filter{Internal: slices.Concat(hostNets, cfg.EgressInternal), Allow: cfg.EgressAllowPrivate}
	s := NewDialerSupervisor(d, driver.DialerSpec{
		Image: image, Node: cfg.Node, Network: cfg.EgressNetwork, LogLevel: strings.ToLower(cfg.LogLevel.String()),
	}, filter.Flags()...)
	rw, err := s.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("egress dialer: %w", err)
	}
	rw.Close()
	slog.Info("egress dialer ready", "image", image, "network", cfg.EgressNetwork)
	return s, nil
}

func warnSharedNetwork(ctx context.Context, d driver.Driver, selfID, network string) {
	nets, err := d.SelfNetworks(ctx, selfID)
	if err != nil {
		slog.Debug("cannot list sandboxd's own networks", "error", err)
		return
	}
	if slices.Contains(nets, network) {
		slog.Warn("the egress dialer joins "+network+", a network sandboxd is on, so sessions can reach sandboxd; "+
			"set DAIV_SANDBOX_EGRESS_PROXY_NETWORK to a network sandboxd is not on", "network", network)
	}
}
