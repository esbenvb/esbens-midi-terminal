//go:build !(darwin && cgo)

package discover

// Discovery for every build without the macOS DNS-SD binding: Windows, Linux,
// and macOS built without cgo. It runs on internal/mdns, a pure-Go mDNS browser,
// instead of a system service. That package carries its own DNS codec because
// the usual ones corrupt exactly the names this project exists to preserve (see
// internal/namematrix); this file only translates its types.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"emmterm/internal/mdns"
)

// browser is the part of *mdns.Browser the adaptor uses.
type browser interface {
	Browse(ctx context.Context) (<-chan mdns.Event, error)
	Resolve(ctx context.Context, name string) (mdns.Instance, error)
	Close() error
}

type mdnsDiscoverer struct{ b browser }

// New returns a Discoverer backed by the pure-Go mDNS browser. It opens no
// socket yet: that happens on the first Browse or Resolve.
func New(log *slog.Logger) (Discoverer, error) {
	b, err := mdns.New(mdns.Config{Log: log})
	if err != nil {
		return nil, err
	}
	return &mdnsDiscoverer{b}, nil
}

func (d *mdnsDiscoverer) Browse(ctx context.Context) (<-chan Event, error) {
	in, err := d.b.Browse(ctx)
	if err != nil {
		return nil, err
	}
	out := make(chan Event)
	go func() {
		defer close(out)
		for ev := range in {
			select {
			case out <- Event{Kind: toKind(ev.Kind), Endpoint: toEndpoint(ev.Instance)}:
			case <-ctx.Done():
				return // the mdns side ends on the same context
			}
		}
	}()
	return out, nil
}

// Resolve does a fresh lookup. Only a lookup that got no answer is ErrNotFound:
// "there is no network interface to ask on" says nothing about the service.
func (d *mdnsDiscoverer) Resolve(ctx context.Context, name string) (Endpoint, error) {
	in, err := d.b.Resolve(ctx, name)
	if err != nil {
		if errors.Is(err, mdns.ErrNotFound) {
			return Endpoint{}, fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		return Endpoint{}, err
	}
	return toEndpoint(in), nil
}

func (d *mdnsDiscoverer) Close() error { return d.b.Close() }

func toKind(k mdns.EventKind) EventKind {
	if k == mdns.Removed {
		return Removed
	}
	return Added
}

func toEndpoint(in mdns.Instance) Endpoint {
	return Endpoint{
		Name:  in.Name,
		Host:  in.Host,
		Addrs: slices.Clone(in.Addrs),
		Port:  in.Port,
		Local: in.Local,
		TXT:   maps.Clone(in.TXT),
	}
}
