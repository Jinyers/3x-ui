package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"github.com/op/go-logging"
)

// probe is one observatory sample: whether the outbound is alive and the
// last_try_time xray reports for it (a new probe advances lastTry).
type probe struct {
	alive   bool
	lastTry int64
}

const testSentinel eventbus.EventType = "test.sentinel"

// runObservatory feeds a probe sequence through applyObservatory with the given
// threshold and returns the outbound.* events it published, in order.
func runObservatory(t *testing.T, threshold int, seq []probe) []eventbus.EventType {
	t.Helper()

	ss := SettingService{}
	if err := ss.SetOutboundDownThreshold(threshold); err != nil {
		t.Fatalf("set threshold: %v", err)
	}

	bus := eventbus.New(256)
	events := make(chan eventbus.Event, 256)
	bus.Subscribe("test", func(e eventbus.Event) { events <- e })
	SetEventBus(bus)
	t.Cleanup(func() {
		SetEventBus(nil)
		bus.Stop()
	})

	s := &XrayMetricsService{settingService: ss}
	for _, p := range seq {
		s.applyObservatory(time.Unix(p.lastTry, 0), map[string]rawObsEntry{
			"proxy": {Alive: p.alive, Delay: 10, LastTryTime: p.lastTry, OutboundTag: "proxy"},
		})
	}

	bus.Publish(eventbus.Event{Type: testSentinel, Source: "x"})
	var got []eventbus.EventType
	for {
		select {
		case e := <-events:
			if e.Type == testSentinel {
				return got
			}
			got = append(got, e.Type)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for events to drain")
		}
	}
}

func TestSampleLogsUnavailabilityOnlyOnStateChanges(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	logDir := t.TempDir()
	t.Setenv("XUI_LOG_FOLDER", logDir)
	logger.InitLogger(logging.DEBUG)
	t.Cleanup(func() {
		logger.InitLogger(logging.ERROR)
		logger.CloseLogger()
	})
	previousHistory := xrayMetrics
	xrayMetrics = newMetricHistory()
	t.Cleanup(func() { xrayMetrics = previousHistory })

	var status atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/debug/vars" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(`{"memstats":{"HeapAlloc":1024,"Sys":2048,"HeapObjects":7,"NumGC":1,"PauseNs":[99]},"observatory":{"proxy":{"alive":true,"delay":42,"last_seen_time":123,"last_try_time":124}}}`))
	})
	first := httptest.NewServer(handler)
	defer first.Close()
	second := httptest.NewServer(handler)
	defer second.Close()
	listenA := strings.TrimPrefix(first.URL, "http://")
	listenB := strings.TrimPrefix(second.URL, "http://")
	s := &XrayMetricsService{}
	base := time.Now().Truncate(2 * time.Second)
	missing := "metrics block not configured in xray template"
	steps := []struct {
		name   string
		listen string
		status int
		reason string
		log    bool
	}{
		{"unconfigured", "", 0, missing, true},
		{"still unconfigured", "", 0, missing, false},
		{"first listener unavailable", listenA, 503, "HTTP 503", true},
		{"same listener and failure", listenA, 503, "HTTP 503", false},
		{"different failure", listenA, 502, "HTTP 502", true},
		{"different listener same failure", listenB, 502, "HTTP 502", true},
		{"recovery", listenB, 200, "", false},
		{"continued live sampling", listenB, 200, "", false},
		{"same failure after recovery", listenB, 502, "HTTP 502", true},
		{"repeated failure after recovery", listenB, 502, "HTTP 502", false},
		{"unconfigured again", "", 0, missing, true},
		{"still unconfigured again", "", 0, missing, false},
	}
	var wantLogs []string
	for i, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			template := `{}`
			if step.listen != "" {
				template = fmt.Sprintf(`{"metrics":{"listen":%q}}`, step.listen)
			}
			if err := s.settingService.saveSetting("xrayTemplateConfig", template); err != nil {
				t.Fatalf("save metrics template: %v", err)
			}
			status.Store(int32(step.status))
			s.Sample(base.Add(time.Duration(i) * 2 * time.Second))
			wantState := xrayMetricsState{Enabled: step.status == 200, Listen: step.listen, Reason: step.reason}
			if got := s.State(); got != wantState {
				t.Errorf("state after sampling = %+v, want %+v", got, wantState)
			}
			if step.log {
				wantLogs = append(wantLogs, "DEBUG - xray metrics unavailable: "+step.reason)
			}
			data, err := os.ReadFile(filepath.Join(logDir, "3xui.log"))
			if err != nil {
				t.Fatalf("read diagnostic log: %v", err)
			}
			var gotLogs []string
			for _, line := range strings.Split(string(data), "\n") {
				if _, message, ok := strings.Cut(line, " DEBUG - xray metrics unavailable: "); ok {
					gotLogs = append(gotLogs, "DEBUG - xray metrics unavailable: "+message)
				}
			}
			if !reflect.DeepEqual(gotLogs, wantLogs) {
				t.Errorf("unavailability diagnostics = %q, want %q", gotLogs, wantLogs)
			}
		})
	}
	for metric, value := range map[string]float64{
		"xrAlloc": 1024, "xrSys": 2048, "xrHeapObjects": 7, "xrNumGC": 1, "xrPauseNs": 99,
	} {
		want := []map[string]any{
			{"t": base.Unix() + 12, "v": value},
			{"t": base.Unix() + 14, "v": value},
		}
		if got := s.AggregateMetric(metric, 2, 100); !reflect.DeepEqual(got, want) {
			t.Errorf("%s live samples = %v, want %v", metric, got, want)
		}
	}
	wantSnapshot := []ObsTagSnapshot{{Tag: "proxy", Alive: true, Delay: 42, LastSeenTime: 123, LastTryTime: 124, UpdatedAt: base.Unix() + 14}}
	if got := s.ObservatorySnapshot(); !reflect.DeepEqual(got, wantSnapshot) {
		t.Errorf("observatory after failed polls = %+v, want %+v", got, wantSnapshot)
	}
	wantObservatory := []map[string]any{
		{"t": base.Unix() + 12, "v": float64(42)},
		{"t": base.Unix() + 14, "v": float64(42)},
	}
	if got := s.AggregateObservatory("proxy", 2, 100); !reflect.DeepEqual(got, wantObservatory) {
		t.Errorf("observatory history = %v, want %v", got, wantObservatory)
	}
}

func TestApplyObservatoryDebounce(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))

	tests := []struct {
		name      string
		threshold int
		seq       []probe
		want      []eventbus.EventType
	}{
		{
			name:      "notifies only after threshold consecutive failed probes",
			threshold: 3,
			seq: []probe{
				{true, 1},
				{false, 2},
				{false, 3},
				{false, 4},
				{false, 5},
				{true, 6},
				{false, 7},
				{true, 8},
			},
			want: []eventbus.EventType{eventbus.EventOutboundDown, eventbus.EventOutboundUp},
		},
		{
			name:      "repeated samples of the same probe do not advance the streak",
			threshold: 3,
			seq:       []probe{{false, 2}, {false, 2}, {false, 2}, {false, 2}, {false, 2}},
			want:      nil,
		},
		{
			name:      "single-probe blip never notifies",
			threshold: 3,
			seq:       []probe{{true, 1}, {false, 2}, {true, 3}},
			want:      nil,
		},
		{
			name:      "threshold 1 keeps the legacy notify-on-first-failure behaviour",
			threshold: 1,
			seq:       []probe{{true, 1}, {false, 2}},
			want:      []eventbus.EventType{eventbus.EventOutboundDown},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runObservatory(t, tt.threshold, tt.seq)
			if len(got) != len(tt.want) {
				t.Fatalf("events = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("event[%d] = %q, want %q (full: %v)", i, got[i], tt.want[i], got)
				}
			}
		})
	}
}

func TestValidObsTag(t *testing.T) {
	tests := []struct {
		name string
		tag  string
		want bool
	}{
		{"plain ascii", "proxy-1", true},
		{"dots and underscores", "warp_us.east", true},
		{"flag emoji", "🇩🇪 Germany", true},
		{"cyrillic", "Германия", true},
		{"spaces allowed", "US proxy 2", true},
		{"empty rejected", "", false},
		{"control char rejected", "bad\x00tag", false},
		{"newline rejected", "bad\ntag", false},
		{"invalid utf8 rejected", string([]byte{0xff, 0xfe}), false},
		{"overlong rejected", strings.Repeat("a", maxObsTagLength+1), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := validObsTag(tc.tag); got != tc.want {
				t.Fatalf("validObsTag(%q) = %v, want %v", tc.tag, got, tc.want)
			}
		})
	}
}

func TestApplyObservatoryKeepsUnicodeTags(t *testing.T) {
	dbDir := t.TempDir()
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	s := &XrayMetricsService{settingService: SettingService{}}
	s.applyObservatory(time.Unix(1000, 0), map[string]rawObsEntry{
		"🇩🇪 Berlin": {Alive: true, Delay: 42, LastTryTime: 1},
	})

	if !s.HasObservatoryTag("🇩🇪 Berlin") {
		t.Fatal("emoji-tagged outbound must appear in the observatory")
	}
	snaps := s.ObservatorySnapshot()
	if len(snaps) != 1 || snaps[0].Tag != "🇩🇪 Berlin" {
		t.Fatalf("snapshot = %+v, want the emoji tag", snaps)
	}
}
