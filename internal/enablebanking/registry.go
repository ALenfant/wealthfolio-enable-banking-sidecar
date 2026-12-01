package enablebanking

import (
	"maps"
	"slices"
	"sync"
)

// Registry holds the clients of the configured applications by app ID, with
// their owner's label. Applications are added and removed while the sidecar
// runs, so it is safe for concurrent use.
type Registry struct {
	mu      sync.RWMutex
	clients map[string]*Client
	owners  map[string]string
}

// NewRegistry returns a registry holding clients (owners left empty).
func NewRegistry(clients map[string]*Client) *Registry {
	r := &Registry{clients: map[string]*Client{}, owners: map[string]string{}}
	maps.Copy(r.clients, clients)
	return r
}

// Get returns the client of an application.
func (r *Registry) Get(appID string) (*Client, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.clients[appID]
	return c, ok
}

// Owner returns the owner's label of an application ("" when unknown).
func (r *Registry) Owner(appID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.owners[appID]
}

// Owners returns a copy of the owner labels by app ID.
func (r *Registry) Owners() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return maps.Clone(r.owners)
}

// Set adds or replaces an application's client.
func (r *Registry) Set(appID string, c *Client, owner string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients[appID], r.owners[appID] = c, owner
}

// Delete removes an application.
func (r *Registry) Delete(appID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.clients, appID)
	delete(r.owners, appID)
}

// IDs returns the app IDs, sorted.
func (r *Registry) IDs() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Sorted(maps.Keys(r.clients))
}

// Len returns the number of applications.
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.clients)
}
