//go:build !(darwin && cgo)

package vport

// NewBackend is not implemented on this platform yet.
func NewBackend(clientName string) (Backend, error) { return nil, ErrUnsupported }

// ListEndpoints is not implemented on this platform yet.
func ListEndpoints() ([]Endpoint, error) { return nil, ErrUnsupported }
