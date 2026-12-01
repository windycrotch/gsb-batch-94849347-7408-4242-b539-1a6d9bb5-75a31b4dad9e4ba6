package pulseaudio

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/jfreymuth/pulse/proto"

	"github.com/b0bbywan/go-odio-api/events"
)

// A feature whose load failed can still be turned off.
func TestSet_DisableAfterLoadFailure(t *testing.T) {
	srv := newFakeServer(hwSink)
	srv.failLoad = map[string]error{tcpModule: errors.New("module initialization failed")}
	p := newTestProcessing(t, srv, false, false)
	reconcile(t, p, ServerPulse)

	if _, err := set(t, p, featureNetworkSink, true, ServerPulse); err == nil {
		t.Fatal("enable succeeded, want the load error")
	}
	assertStatus(t, p, featureNetworkSink, ProcessingFeature{State: stateError, Error: "module initialization failed"})

	srv.calls = nil
	changed, err := set(t, p, featureNetworkSink, false, ServerPulse)

	if err != nil {
		t.Fatalf("disable after a load failure: %v", err)
	}
	if want := []ProcessingFeature{{Name: featureNetworkSink, State: stateDisabled}}; !reflect.DeepEqual(changed, want) {
		t.Errorf("changed = %v, want %v", changed, want)
	}
	assertStatus(t, p, featureNetworkSink, disabled)
}

// An enable that failed half-way — the module loaded, taking the default
// failed — leaves no half-loaded state behind once turned off.
func TestSet_DisableAfterPartialFailure(t *testing.T) {
	srv := newFakeServer(hwSink)
	p := newTestProcessing(t, srv, false, false)
	reconcile(t, p, ServerPulse)

	srv.failDefault = true
	if _, err := set(t, p, featureMono, true, ServerPulse); err == nil {
		t.Fatal("enable succeeded, want the set-default error")
	}
	assertStatus(t, p, featureMono, ProcessingFeature{State: stateError, Error: "no such entity"})
	srv.failDefault = false

	srv.calls = nil
	if _, err := set(t, p, featureMono, false, ServerPulse); err != nil {
		t.Fatalf("disable after a partial failure: %v", err)
	}

	assertCalls(t, srv, "unload 101")
	assertStatus(t, p, featureMono, disabled)
	assertOwned(t, p, featureMono)
	if len(srv.mods) != 0 {
		t.Errorf("modules left loaded: %v", srv.mods)
	}
}

// The config of an active feature stops applying (the LAN is gone) and the
// feature errors; turning it off unloads its modules all the same.
func TestSet_DisableFeatureInConfigError(t *testing.T) {
	srv := newFakeServer(hwSink)
	p := newTestProcessing(t, srv, false, true)
	reconcile(t, p, ServerPulse)

	linkLocal := hostAddrs(t, "169.254.3.4/16")
	p.reconcile(ServerPulse, srv.def, linkLocal)
	assertStatus(t, p, featureNetworkSink, ProcessingFeature{State: stateError, Error: errNoLANSubnet.Error()})

	srv.calls = nil
	changed, err := p.set(featureNetworkSink, false, ServerPulse, srv.def, linkLocal)

	if err != nil {
		t.Fatalf("disable in config error: %v", err)
	}
	if want := []ProcessingFeature{{Name: featureNetworkSink, State: stateDisabled}}; !reflect.DeepEqual(changed, want) {
		t.Errorf("changed = %v, want %v", changed, want)
	}
	assertCalls(t, srv, "unload 101", "unload 102")
	assertStatus(t, p, featureNetworkSink, disabled)
	assertOwned(t, p, featureNetworkSink)
	if len(srv.mods) != 0 {
		t.Errorf("modules left loaded: %v", srv.mods)
	}
}

// Every feature removed from the config: the modules odio loaded are
// unloaded, the default sink handed back first.
func TestReconcile_ConfigEmptiedUnloadsOrphans(t *testing.T) {
	srv := newFakeServer(hwSink)
	p := newTestProcessing(t, srv, true, true)
	reconcile(t, p, ServerPulse)
	srv.calls = nil

	cfg := processingCfg()
	cfg.Mono.Enabled = false
	cfg.NetworkSink.Enabled = false
	p = reopen(p, cfg)
	if p == nil {
		t.Fatal("newProcessing = nil with orphans in the ledger, want them unloaded")
	}
	reconcile(t, p, ServerPulse)

	assertCalls(t, srv,
		"default "+hwSink, "unload 101",
		"unload 102", "unload 103",
	)
	if len(srv.mods) != 0 {
		t.Errorf("modules left loaded: %v", srv.mods)
	}
	if got := openLedger(p.ledger.path).features; len(got) != 0 {
		t.Errorf("ledger = %+v, want empty", got)
	}
	if srv.def != hwSink {
		t.Errorf("default sink = %s, want %s back", srv.def, hwSink)
	}
}

// An orphan whose unload fails stays in the ledger: the next reconcile
// retries instead of forgetting a module still loaded.
func TestReconcile_OrphanUnloadFailureRetried(t *testing.T) {
	srv := newFakeServer(hwSink)
	p := newTestProcessing(t, srv, true, false)
	reconcile(t, p, ServerPulse)
	srv.calls = nil

	cfg := processingCfg()
	cfg.Mono.Enabled = false

	srv.failUnload = true
	p = reopen(p, cfg)
	reconcile(t, p, ServerPulse)

	// the default sink was handed back, the unload failed and is retried later
	assertCalls(t, srv, "default "+hwSink, "unload 101")
	if len(srv.mods) != 1 {
		t.Fatalf("mods = %v, want the mono module still loaded", srv.mods)
	}
	if _, ok := openLedger(p.ledger.path).features[featureMono]; !ok {
		t.Fatal("mono dropped from the ledger although its module is still loaded")
	}

	srv.failUnload = false
	srv.calls = nil
	p = reopen(p, cfg)
	reconcile(t, p, ServerPulse)

	assertCalls(t, srv, "unload 101")
	if len(srv.mods) != 0 {
		t.Errorf("modules left loaded: %v", srv.mods)
	}
	if _, ok := openLedger(p.ledger.path).features[featureMono]; ok {
		t.Error("mono still in the ledger after a successful unload")
	}
}

// After a server restart, the new instance reuses the module indexes: a
// foreign module landing on a recorded index is not odio's — odio loads its
// own again and never unloads the foreign one.
func TestServerRestarted_ForeignModuleAtReusedIndex(t *testing.T) {
	srv := newFakeServer(hwSink)
	p := newTestProcessing(t, srv, true, false)
	reconcile(t, p, ServerPulse) // mono at 101

	srv.restart()
	// someone else loads an identical mono, getting the reused index 101
	if _, err := srv.loadModule(remapModule, monoArgs); err != nil {
		t.Fatal(err)
	}
	srv.calls = nil

	p.serverRestarted()
	reconcile(t, p, ServerPulse)

	assertCalls(t, srv, "load "+remapModule+" "+monoArgs, "default mono")
	assertOwned(t, p, featureMono, record{Index: 102, Name: remapModule, Args: monoArgs})
	assertStatus(t, p, featureMono, active)

	// turning mono off unloads odio's module only
	srv.calls = nil
	if _, err := set(t, p, featureMono, false, ServerPulse); err != nil {
		t.Fatalf("disable: %v", err)
	}
	assertCalls(t, srv, "default "+hwSink, "unload 102")
	if len(srv.mods) != 1 || srv.mods[0].ModuleIndex != 101 {
		t.Errorf("mods = %v, want the foreign mono alone", srv.mods)
	}
	assertOwned(t, p, featureMono)
}

// A reconnect after the connection was established forgets the module
// records — the server they were loaded on is gone — but keeps the intents;
// a reconnect before any connection trusts them still.
func TestReconnect_ServerRestartForgetsModules(t *testing.T) {
	newBackend := func(t *testing.T, srv *fakeServer) *PulseAudioBackend {
		t.Helper()
		pa := &PulseAudioBackend{
			address: filepath.Join(t.TempDir(), "native"),
			events:  make(chan events.Event, 2),
		}
		pa.processing = newTestProcessing(t, srv, true, false)
		reconcile(t, pa.processing, ServerPulse)
		return pa
	}

	t.Run("connected before", func(t *testing.T) {
		srv := newFakeServer(hwSink)
		pa := newBackend(t, srv)
		pa.server = &proto.GetServerInfoReply{}

		// the dial fails, the ledger is already reset
		if err := pa.Reconnect(); err == nil {
			t.Fatal("Reconnect succeeded, want the dial to fail")
		}

		assertOwned(t, pa.processing, featureMono)
		if !pa.processing.ledger.features[featureMono].Loaded {
			t.Error("mono intent lost on reconnect")
		}
	})
	t.Run("never connected", func(t *testing.T) {
		srv := newFakeServer(hwSink)
		pa := newBackend(t, srv)

		if err := pa.Reconnect(); err == nil {
			t.Fatal("Reconnect succeeded, want the dial to fail")
		}

		assertOwned(t, pa.processing, featureMono, record{Index: 101, Name: remapModule, Args: monoArgs})
	})
}

// Rapid toggles of the same feature: the last intent wins, no duplicate
// modules, no half-loaded state.
func TestSet_ConcurrentTogglesLastIntentWins(t *testing.T) {
	srv := newFakeServer(hwSink)
	p := newTestProcessing(t, srv, false, false)
	reconcile(t, p, ServerPulse)
	addrs := hostAddrs(t, "192.168.1.42/24")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = p.set(featureMono, true, ServerPulse, hwSink, addrs)
		}()
		go func() {
			defer wg.Done()
			_, _ = p.set(featureMono, false, ServerPulse, hwSink, addrs)
		}()
	}
	wg.Wait()

	// finish with a known last intent
	if _, err := p.set(featureMono, true, ServerPulse, hwSink, addrs); err != nil {
		t.Fatalf("final enable: %v", err)
	}

	assertStatus(t, p, featureMono, active)
	var mono []*proto.GetModuleInfoReply
	for _, m := range srv.mods {
		if m.ModuleName == remapModule {
			mono = append(mono, m)
		}
	}
	if len(mono) != 1 {
		t.Fatalf("%d mono modules loaded, want exactly one", len(mono))
	}
	owned := p.ledger.modules(featureMono)
	if len(owned) != 1 || owned[0].Index != mono[0].ModuleIndex {
		t.Errorf("owned = %+v, want the loaded module alone", owned)
	}

	if _, err := p.set(featureMono, false, ServerPulse, srv.def, addrs); err != nil {
		t.Fatalf("final disable: %v", err)
	}
	assertStatus(t, p, featureMono, disabled)
	if len(srv.mods) != 0 {
		t.Errorf("modules left loaded: %v", srv.mods)
	}
	assertOwned(t, p, featureMono)
}

// An external unload turns the feature off and unloads its remaining modules.
func TestRefresh_ExternalUnloadCleansUpRemaining(t *testing.T) {
	srv := newFakeServer(hwSink)
	p := newTestProcessing(t, srv, false, true)
	reconcile(t, p, ServerPulse)
	// the tcp module unloaded by someone else, zeroconf left behind
	srv.mods = slices.DeleteFunc(srv.mods, func(m *proto.GetModuleInfoReply) bool { return m.ModuleName == tcpModule })
	srv.calls = nil

	changed := p.refresh()

	if want := []ProcessingFeature{{Name: featureNetworkSink, State: stateDisabled}}; !reflect.DeepEqual(changed, want) {
		t.Errorf("changed = %v, want %v", changed, want)
	}
	assertCalls(t, srv, "unload 102")
	assertStatus(t, p, featureNetworkSink, disabled)
	assertOwned(t, p, featureNetworkSink)
	if len(srv.mods) != 0 {
		t.Errorf("modules left loaded: %v", srv.mods)
	}
}
