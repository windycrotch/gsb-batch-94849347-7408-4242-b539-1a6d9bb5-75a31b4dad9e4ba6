package pulseaudio

import (
	"reflect"
	"testing"

	"github.com/jfreymuth/pulse/proto"

	"github.com/b0bbywan/go-odio-api/events"
)

func TestModuleEvent_NotifiesProcessingChanges(t *testing.T) {
	srv := newFakeServer(hwSink)
	pa := &PulseAudioBackend{events: make(chan events.Event, 2)}
	pa.processing = newTestProcessing(t, srv, false, true)
	reconcile(t, pa.processing, ServerPulse)
	srv.mods = nil // unloaded by someone else
	l := &Listener{backend: pa}
	ev := proto.SubscribeEvent{Event: proto.EventModule | proto.EventRemove, Index: 101}

	l.handle(ev)
	l.handle(ev)

	want := events.Event{
		Type: events.TypeAudioProcessing,
		Data: []ProcessingFeature{{Name: featureNetworkSink, State: stateDisabled}},
	}
	select {
	case got := <-pa.events:
		if !reflect.DeepEqual(got, want) {
			t.Errorf("event = %+v, want %+v", got, want)
		}
	default:
		t.Fatal("no event")
	}
	select {
	case e := <-pa.events:
		t.Errorf("unexpected second event %+v", e)
	default:
	}
}

// The hardware output a sink sits on can disappear without a module event of
// its own: sink and server events must still drive the processing state off.
func TestSinkAndServerEvents_RefreshProcessing(t *testing.T) {
	for _, facility := range []proto.SubscriptionEventType{proto.EventSink, proto.EventServer} {
		t.Run(facility.String(), func(t *testing.T) {
			srv := newFakeServer(hwSink)
			pa := &PulseAudioBackend{events: make(chan events.Event, 2)}
			pa.processing = newTestProcessing(t, srv, true, false)
			reconcile(t, pa.processing, ServerPulse)
			// the remap module vanishes with its master
			srv.mods = nil
			l := &Listener{backend: pa}

			l.handle(proto.SubscribeEvent{Event: facility | proto.EventRemove, Index: 1})

			want := events.Event{
				Type: events.TypeAudioProcessing,
				Data: []ProcessingFeature{{Name: featureMono, State: stateDisabled}},
			}
			select {
			case got := <-pa.events:
				if !reflect.DeepEqual(got, want) {
					t.Errorf("event = %+v, want %+v", got, want)
				}
			default:
				t.Fatal("no processing event")
			}
		})
	}
}

// Before the first reconcile a processing event must not panic on the empty
// feature state.
func TestModuleEvent_BeforeFirstReconcile(t *testing.T) {
	srv := newFakeServer(hwSink)
	pa := &PulseAudioBackend{events: make(chan events.Event, 2)}
	pa.processing = newTestProcessing(t, srv, false, true)
	l := &Listener{backend: pa}

	l.handle(proto.SubscribeEvent{Event: proto.EventModule | proto.EventRemove, Index: 1})
	l.handle(proto.SubscribeEvent{Event: proto.EventSink | proto.EventChange, Index: 1})

	select {
	case e := <-pa.events:
		t.Errorf("unexpected event before reconcile: %+v", e)
	default:
	}
}
