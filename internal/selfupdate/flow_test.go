package selfupdate

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// fakeHost records what the updater asks of the application: emitted statuses,
// opened windows and quit requests. It exists to prove the update flow never
// opens a window and never restarts the app unless an install succeeded.
type fakeHost struct {
	mu      sync.Mutex
	events  []Status
	windows int
	quits   int
}

func (h *fakeHost) Emit(name string, data ...any) bool {
	if name != StatusEvent {
		return true
	}
	for _, d := range data {
		if s, ok := d.(Status); ok {
			h.mu.Lock()
			h.events = append(h.events, s)
			h.mu.Unlock()
		}
	}
	return true
}

func (h *fakeHost) OnEvent(string, func(any)) func() { return func() {} }

func (h *fakeHost) OpenWindow(updater.WindowOptions) updater.WindowHandle {
	h.mu.Lock()
	h.windows++
	h.mu.Unlock()
	return nil
}

func (h *fakeHost) Quit() {
	h.mu.Lock()
	h.quits++
	h.mu.Unlock()
}

func (h *fakeHost) phases() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.events))
	for _, e := range h.events {
		out = append(out, e.Phase)
	}
	return out
}

func (h *fakeHost) last() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.events) == 0 {
		return Status{}
	}
	return h.events[len(h.events)-1]
}

type fakeProvider struct {
	rel         *updater.Release
	checkErr    error
	downloadErr error
}

func (p *fakeProvider) Name() string { return "fake" }

func (p *fakeProvider) Check(context.Context, updater.CheckRequest) (*updater.Release, error) {
	return p.rel, p.checkErr
}

func (p *fakeProvider) Download(context.Context, *updater.Release, io.Writer, func(int64, int64)) error {
	return p.downloadErr
}

func newTestUpdater(t *testing.T, host *fakeHost, p updater.Provider) *updater.Updater {
	t.Helper()
	// Status reports travel through the package-level emitter (main wires it to
	// the app event bus); point it at the recorder for the duration of the test.
	SetEmitter(func(name string, data ...any) { host.Emit(name, data...) })
	t.Cleanup(func() { SetEmitter(nil) })
	u := updater.New(host)
	if err := u.Init(updater.Config{
		CurrentVersion: "1.0.0",
		Providers:      []updater.Provider{p},
		Window:         updater.WindowNone,
	}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return u
}

func TestUpdateNowUpToDateStaysInline(t *testing.T) {
	host := &fakeHost{}
	u := newTestUpdater(t, host, &fakeProvider{})

	if err := UpdateNow(context.Background(), u); err != nil {
		t.Fatalf("UpdateNow: %v", err)
	}
	got := host.phases()
	want := []string{PhaseChecking, PhaseUpToDate}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("phases = %v, want %v", got, want)
	}
	if host.windows != 0 {
		t.Fatalf("opened %d window(s); the inline flow must never open one", host.windows)
	}
	if host.quits != 0 {
		t.Fatalf("requested %d quit(s) for an up-to-date check", host.quits)
	}
}

func TestUpdateNowDownloadFailureDoesNotRestart(t *testing.T) {
	host := &fakeHost{}
	rel := &updater.Release{Version: "2.0.0", Artifact: updater.Artifact{Filename: "db-fly-gui.exe"}}
	u := newTestUpdater(t, host, &fakeProvider{rel: rel, downloadErr: errors.New("network down")})

	if err := UpdateNow(context.Background(), u); err == nil {
		t.Fatal("UpdateNow returned nil for a failed download")
	}
	got := host.phases()
	if len(got) < 2 || got[0] != PhaseChecking || got[1] != PhaseAvailable {
		t.Fatalf("phases = %v, want checking then available", got)
	}
	if last := host.last(); last.Phase != PhaseError || last.Error == "" {
		t.Fatalf("last status = %+v, want an error with a reason", last)
	}
	if host.windows != 0 {
		t.Fatalf("opened %d window(s); the inline flow must never open one", host.windows)
	}
	if host.quits != 0 {
		t.Fatalf("restarted the app even though the download failed")
	}
}

func TestCheckQuietOnlyReportsAvailability(t *testing.T) {
	host := &fakeHost{}
	rel := &updater.Release{Version: "2.0.0"}
	u := newTestUpdater(t, host, &fakeProvider{rel: rel})

	if err := checkQuiet(context.Background(), u); err != nil {
		t.Fatalf("checkQuiet: %v", err)
	}
	got := host.phases()
	if len(got) != 1 || got[0] != PhaseAvailable {
		t.Fatalf("phases = %v, want a single available status", got)
	}
	if host.quits != 0 {
		t.Fatalf("background check restarted the app")
	}
}

func TestCheckQuietStaysSilentWhenUpToDate(t *testing.T) {
	host := &fakeHost{}
	u := newTestUpdater(t, host, &fakeProvider{})

	if err := checkQuiet(context.Background(), u); err != nil {
		t.Fatalf("checkQuiet: %v", err)
	}
	if got := host.phases(); len(got) != 0 {
		t.Fatalf("phases = %v, want none", got)
	}
}

func TestBeginFlowIsExclusive(t *testing.T) {
	if !beginFlow(0) {
		t.Fatal("first beginFlow was refused")
	}
	if beginFlow(0) {
		t.Fatal("second beginFlow was granted while the first was active")
	}
	endFlow()
	if !beginFlow(0) {
		t.Fatal("beginFlow was refused after endFlow")
	}
	endFlow()
}
