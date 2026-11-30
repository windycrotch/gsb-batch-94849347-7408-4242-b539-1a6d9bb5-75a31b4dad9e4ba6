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
type processing struct {
	mu       sync.Mutex
	srv      moduleServer
	cfg      *config.ProcessingConfig
	ledger   *ledger
	features []feature                        // as last reconciled
	state    cache.Value[[]ProcessingFeature] // in features order
}

// newProcessing is nil when no feature is enabled.
func newProcessing(cfg *config.ProcessingConfig, srv moduleServer) *processing {
	if cfg == nil || !cfg.Mono.Enabled && !cfg.NetworkSink.Enabled && !cfg.ZeroconfDiscover.Enabled {
		return nil
	}
	return &processing{srv: srv, cfg: cfg, ledger: openLedger(cfg.LedgerFile)}
}

// reconcile brings the server in line with the wanted features and returns
// those whose state changed. defaultSink is the server's current one and
// cookie its instance cookie, which changes when the server restarts. A
// feature is wanted as last recorded, so as before a server or odio restart,
// or as onBoot for a new session.
func (p *processing) reconcile(kind AudioServerKind, defaultSink string, cookie uint32, addrs []net.Addr) []ProcessingFeature {
	p.mu.Lock()
	defer p.mu.Unlock()

	changed, err := p.reconcileLocked(buildFeatures(p.cfg, kind, addrs), defaultSink, cookie)
	if err != nil {
		logger.Warn("[pulseaudio] processing: listing modules: %v", err)
	}
	return changed
}

// set turns name on or off, reconciles and returns the features whose state
// changed. A failure never leaves the wanted state ahead of reality: the
// ledger keeps (and saves) its previous value, and modules a failed toggle
// just loaded are unloaded again.
func (p *processing) set(name featureName, enabled bool, kind AudioServerKind, defaultSink string, cookie uint32, addrs []net.Addr) ([]ProcessingFeature, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	features := buildFeatures(p.cfg, kind, addrs)
	if !slices.ContainsFunc(features, func(f feature) bool { return f.name == name }) {
		return nil, &NotFoundError{Resource: "processing feature", Name: string(name)}
	}
	e := p.ledger.entry(name, enabled)
	prev := e.Loaded
	before := slices.Clone(e.Modules)
	e.Loaded = enabled
	changed, err := p.reconcileLocked(features, defaultSink, cookie)
	if err != nil {
		e.Loaded = prev
		return nil, err
	}

	for _, st := range p.state.Load() {
		if st.Name != name || st.State != stateError {
			continue
		}
		if featuresConfigError(features, name) {
			// A config that cannot apply keeps the previous intention and the
			// modules already loaded for it.
			return changed, errors.New(st.Error)
		}
		// A load that failed must not be remembered as enabled, nor leave
		// modules the failed toggle loaded: a later restart would retry the
		// load forever or reconcile against half a feature.
		e.Loaded = prev
		p.rollback(name, before, defaultSink)
		return changed, errors.New(st.Error)
	}
	return changed, nil
}

func featuresConfigError(features []feature, name featureName) bool {
	return slices.ContainsFunc(features, func(f feature) bool { return f.name == name && f.err != nil })
}

// rollback unloads the modules recorded for name that were not there before
// the failed toggle, then restores the previous records and wanted state.
func (p *processing) rollback(name featureName, before []record, defaultSink string) {
	for _, r := range p.ledger.modules(name) {
		if slices.ContainsFunc(before, func(b record) bool { return b.Index == r.Index }) {
			continue
		}
		var actions []moduleAction
		actions, defaultSink = unloadActions(r, defaultSink)
		for _, a := range actions {
			if err := p.run(name, a); err != nil {
				logger.Warn("[pulseaudio] %s: rollback: %v", name, err)
			}
		}
	}
	p.ledger.entry(name, false).Modules = before
	p.ledger.save()
}

// reconcileLocked applies features; p.mu is held.
func (p *processing) reconcileLocked(features []feature, defaultSink string, cookie uint32) ([]ProcessingFeature, error) {
	loaded, err := p.srv.modules()
	if err != nil {
		return nil, err
	}
	// A restarted server reuses indexes: records from the previous instance
	// could match someone else's module, so drop them before any ownership
	// decision and reload our own from the wanted states.
	if p.ledger.resetGeneration(cookie) {
		logger.Info("[pulseaudio] audio server restarted, previous module records are void")
	}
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

// dropOrphans unloads the modules of features no longer in the config.
func (p *processing) dropOrphans(features []feature, defaultSink string) {
	for name, e := range p.ledger.features {
		if slices.ContainsFunc(features, func(f feature) bool { return f.name == name }) {
			continue
		}
		logger.Info("[pulseaudio] %s no longer configured, unloading its modules", name)
		for _, a := range orphanActions(e.Modules, defaultSink) {
			if err := p.run(name, a); err != nil {
				logger.Warn("[pulseaudio] %s: %v", name, err)
			}
		}
		delete(p.ledger.features, name)
	}
}

func (p *processing) reconcileFeature(f feature, defaultSink string) ProcessingFeature {
	want := p.ledger.wanted(f.name, f.onBoot)
	switch {
	case f.err != nil && want:
		logger.Error("[pulseaudio] %s: %v", f.name, f.err)
		return ProcessingFeature{Name: f.name, State: stateError, Error: f.err.Error()}
	case f.err != nil:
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
// whose required module is gone turns off. Nothing is loaded or unloaded.
func (p *processing) refresh() []ProcessingFeature {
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
	if len(next) != len(p.features) {
		return nil // nothing publishable before the first reconcile
	}
	for i, f := range p.features {
		if next[i].State == stateActive && !f.present(p.ledger.modules(f.name)) {
			logger.Info("[pulseaudio] %s unloaded by someone else, turned off", f.name)
			p.ledger.features[f.name].Loaded = false
			next[i] = ProcessingFeature{Name: f.name, State: stateDisabled}
		}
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
