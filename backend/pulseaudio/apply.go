package pulseaudio

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"

	"github.com/jfreymuth/pulse/proto"

	"github.com/b0bbywan/go-odio-api/cache"
	"github.com/b0bbywan/go-odio-api/config"
	"github.com/b0bbywan/go-odio-api/logger"
)

// moduleServer is what processing needs from the audio server.
type moduleServer interface {
	modules() ([]*proto.GetModuleInfoReply, error)
	loadModule(name, args string) (uint32, error)
	unloadModule(index uint32) error
	setDefaultSink(name string) error
}

var _ moduleServer = (*PulseAudioBackend)(nil)

type featureState string

const (
	stateDisabled featureState = "disabled"
	stateActive   featureState = "active"
	stateError    featureState = "error"
)

// ProcessingFeature is a feature's runtime state; Error is the reason of an
// error.
type ProcessingFeature struct {
	Name  featureName  `json:"name"`
	State featureState `json:"state"`
	Error string       `json:"error,omitempty"`
}

// processing keeps the server's modules in line with what odio wants of each
// feature, and the state it got.
//
// mu guards the ledger, the features and the state; reconcileMu serializes
// the operations on the server (reconcile, set, refresh, serverRestarted) so
// concurrent ones cannot load a module twice or act on a stale module list.
// An intent is recorded under mu alone, before queueing on reconcileMu: the
// last one recorded is the one a reconcile applies.
type processing struct {
	mu          sync.Mutex
	reconcileMu sync.Mutex
	srv         moduleServer
	cfg         *config.ProcessingConfig
	ledger      *ledger
	features    []feature                        // as last reconciled
	lastDefault string                           // default sink as last reconciled
	state       cache.Value[[]ProcessingFeature] // in features order
}

// newProcessing is nil when no feature is enabled and the ledger is empty. A
// ledger left by features since removed from the config still needs one:
// their modules are orphans to unload.
func newProcessing(cfg *config.ProcessingConfig, srv moduleServer) *processing {
	if cfg == nil {
		return nil
	}
	l := openLedger(cfg.LedgerFile)
	if !cfg.Mono.Enabled && !cfg.NetworkSink.Enabled && !cfg.ZeroconfDiscover.Enabled && len(l.features) == 0 {
		return nil
	}
	return &processing{srv: srv, cfg: cfg, ledger: l}
}

// reconcile brings the server in line with the wanted features and returns
// those whose state changed. defaultSink is the server's current one. A
// feature is wanted as last recorded, so as before a server or odio restart,
// or as onBoot for a new session.
func (p *processing) reconcile(kind AudioServerKind, defaultSink string, addrs []net.Addr) []ProcessingFeature {
	p.reconcileMu.Lock()
	defer p.reconcileMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()

	changed, err := p.reconcileLocked(buildFeatures(p.cfg, kind, addrs), defaultSink)
	if err != nil {
		logger.Warn("[pulseaudio] processing: listing modules: %v", err)
	}
	return changed
}

// set records name's new wanted state — the last intent wins and is kept even
// when applying it fails, so a restart still restores it — then reconciles
// and returns the features whose state changed; it fails if name ends in
// error.
func (p *processing) set(name featureName, enabled bool, kind AudioServerKind, defaultSink string, addrs []net.Addr) ([]ProcessingFeature, error) {
	features := buildFeatures(p.cfg, kind, addrs)
	if !slices.ContainsFunc(features, func(f feature) bool { return f.name == name }) {
		return nil, &NotFoundError{Resource: "processing feature", Name: string(name)}
	}

	// The intent first, outside the reconcile serialization: rapid toggles
	// are applied newest last, whatever order the reconciles run in.
	p.mu.Lock()
	p.ledger.entry(name, enabled).Loaded = enabled
	p.ledger.save()
	p.mu.Unlock()

	p.reconcileMu.Lock()
	defer p.reconcileMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()

	changed, err := p.reconcileLocked(features, defaultSink)
	if err != nil {
		return nil, err
	}

	for _, st := range p.state.Load() {
		if st.Name == name && st.State == stateError {
			return changed, errors.New(st.Error)
		}
	}
	return changed, nil
}

// serverRestarted forgets every recorded module: the server they were loaded
// on is gone, and its new instance reuses the module indexes, so a record
// could now match a module someone else loaded. The intents stay; the
// reconcile of the coming start restores them.
func (p *processing) serverRestarted() {
	p.reconcileMu.Lock()
	defer p.reconcileMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, e := range p.ledger.features {
		e.Modules = nil
	}
	p.ledger.save()
}

// reconcileLocked applies features; reconcileMu and mu are held.
func (p *processing) reconcileLocked(features []feature, defaultSink string) ([]ProcessingFeature, error) {
	loaded, err := p.srv.modules()
	if err != nil {
		return nil, err
	}
	p.lastDefault = defaultSink
	p.ledger.prune(loaded)
	p.dropOrphans(features, defaultSink)

	next := make([]ProcessingFeature, 0, len(features))
	for _, f := range features {
		next = append(next, p.reconcileFeature(f, defaultSink))
	}
	p.features = features
	p.ledger.save()
	return p.store(next), nil
}

// dropOrphans unloads the modules of features no longer in the config, in
// feature name order. The ledger entry of one whose unload fails is kept, so
// the next reconcile retries instead of forgetting a module still loaded.
func (p *processing) dropOrphans(features []feature, defaultSink string) {
	names := make([]featureName, 0, len(p.ledger.features))
	for name := range p.ledger.features {
		if !slices.ContainsFunc(features, func(f feature) bool { return f.name == name }) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	for _, name := range names {
		e := p.ledger.features[name]
		logger.Info("[pulseaudio] %s no longer configured, unloading its modules", name)
		failed := false
		for _, a := range orphanActions(e.Modules, defaultSink) {
			err := p.run(name, a)
			switch {
			case err == nil:
			case a.optional:
				logger.Warn("[pulseaudio] %s: %v", name, err)
			default:
				logger.Warn("[pulseaudio] %s: %v", name, err)
				failed = true
			}
		}
		if !failed {
			delete(p.ledger.features, name)
		}
	}
}

func (p *processing) reconcileFeature(f feature, defaultSink string) ProcessingFeature {
	want := p.ledger.wanted(f.name, f.onBoot)
	switch {
	case f.err != nil && want:
		logger.Error("[pulseaudio] %s: %v", f.name, f.err)
		return ProcessingFeature{Name: f.name, State: stateError, Error: f.err.Error()}
	case f.err != nil:
		// Unwanted and unappliable: still unload what odio loaded, so the
		// feature can always be turned off.
		if err := p.apply(f.name, f.plan(p.ledger.modules(f.name), false, defaultSink)); err != nil {
			return ProcessingFeature{Name: f.name, State: stateError, Error: err.Error()}
		}
		return ProcessingFeature{Name: f.name, State: stateDisabled}
	}
	if err := p.apply(f.name, f.plan(p.ledger.modules(f.name), want, defaultSink)); err != nil {
		return ProcessingFeature{Name: f.name, State: stateError, Error: err.Error()}
	}
	if !want {
		return ProcessingFeature{Name: f.name, State: stateDisabled}
	}
	return ProcessingFeature{Name: f.name, State: stateActive}
}

// refresh follows odio's modules unloaded by someone else: an active feature
// whose required module is gone turns off, and its remaining modules are
// unloaded, the default sink handed back first when one of them holds it.
func (p *processing) refresh() []ProcessingFeature {
	p.reconcileMu.Lock()
	defer p.reconcileMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()

	loaded, err := p.srv.modules()
	if err != nil {
		logger.Debug("[pulseaudio] processing: listing modules: %v", err)
		return nil
	}
	if !p.ledger.prune(loaded) {
		return nil
	}

	next := slices.Clone(p.state.Load())
	for i, f := range p.features {
		if next[i].State != stateActive || f.present(p.ledger.modules(f.name)) {
			continue
		}
		logger.Info("[pulseaudio] %s unloaded by someone else, turned off", f.name)
		p.ledger.features[f.name].Loaded = false
		for _, a := range f.plan(p.ledger.modules(f.name), false, p.lastDefault) {
			if err := p.run(f.name, a); err != nil {
				logger.Warn("[pulseaudio] %s: %v", f.name, err)
			}
		}
		next[i] = ProcessingFeature{Name: f.name, State: stateDisabled}
	}
	p.ledger.save()
	return p.store(next)
}

// apply runs the actions of feature name, stopping at the first failure but
// for optional ones.
func (p *processing) apply(name featureName, actions []moduleAction) error {
	for _, a := range actions {
		err := p.run(name, a)
		switch {
		case err == nil:
		case a.optional:
			logger.Warn("[pulseaudio] %s: %v", name, err)
		default:
			logger.Error("[pulseaudio] %s: %v", name, err)
			return err
		}
	}
	return nil
}

// store publishes next and returns the features whose state changed.
func (p *processing) store(next []ProcessingFeature) []ProcessingFeature {
	prev := p.state.Load()
	var changed []ProcessingFeature
	for i, st := range next {
		if i >= len(prev) || prev[i] != st {
			changed = append(changed, st)
		}
	}
	if changed != nil {
		p.state.Store(next)
	}
	return changed
}

// run runs a, recording in the ledger the modules of feature name it loads
// or unloads.
func (p *processing) run(name featureName, a moduleAction) error {
	switch a.kind {
	case actionLoad:
		logger.Info("[pulseaudio] loading %s %s", a.module, a.args)
		index, err := p.srv.loadModule(a.module, a.args)
		if err == nil {
			p.ledger.add(name, record{Index: index, Name: a.module, Args: a.args})
		}
		return err
	case actionUnload:
		logger.Info("[pulseaudio] unloading %s #%d", a.module, a.index)
		err := p.srv.unloadModule(a.index)
		if err == nil {
			p.ledger.remove(name, a.index)
		}
		return err
	case actionSetDefault:
		logger.Info("[pulseaudio] setting default sink %s", a.sink)
		return p.srv.setDefaultSink(a.sink)
	default:
		return fmt.Errorf("unknown action %d", a.kind)
	}
}
