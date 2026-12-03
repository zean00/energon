package driver

import (
	"fmt"
	"sort"
	"sync"
)

// Factory constructs a Driver instance for one configured inverter.
type Factory func(meta InverterMeta) (Driver, error)

var (
	regMu     sync.RWMutex
	factories = map[string]Factory{}
)

// Register registers a driver factory by name (typically called from init()).
func Register(name string, fn Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	if name == "" || fn == nil {
		panic("driver: empty name or nil factory")
	}
	factories[name] = fn
}

// New instantiates the driver referenced by meta.Brand.
func New(meta InverterMeta) (Driver, error) {
	regMu.RLock()
	fn, ok := factories[meta.Brand]
	regMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown inverter driver %q (registered: %v)", meta.Brand, List())
	}
	return fn(meta)
}

// List returns the sorted names of all registered inverter drivers.
func List() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
