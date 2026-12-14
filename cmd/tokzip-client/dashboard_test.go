package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDashboardRelayCapabilities(test *testing.T) {
	for _, fixture := range []struct {
		name   string
		fields string
	}{
		{"legacy", ""},
		{"gzip off", `,"cache_capacity_bytes":33554432,"max_inner_bytes":10485760,"downlink_gzip":false`},
		{"gzip on", `,"cache_capacity_bytes":268435456,"max_inner_bytes":67108864,"downlink_gzip":true`},
	} {
		test.Run(fixture.name, func(test *testing.T) {
			payload := `{"ok":true,"cache_bytes":25165824` + fixture.fields + `}`
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/healthz" {
					http.NotFound(writer, request)
					return
				}
				_, _ = io.WriteString(writer, payload)
			}))
			defer server.Close()
			relay := &relayRuntime{profile: RelayProfile{RelayURL: server.URL + "/v1/relay"}, fastClient: server.Client()}
			item := new(ClientApp).probeOneRelayHealth(test.Context(), 0, relay)
			encoded, err := json.Marshal(item)
			if err != nil {
				test.Fatal(err)
			}
			var got, want map[string]any
			if err := json.Unmarshal(encoded, &got); err != nil {
				test.Fatal(err)
			}
			if err := json.Unmarshal([]byte(payload), &want); err != nil {
				test.Fatal(err)
			}
			for _, field := range []string{"ok", "cache_bytes", "cache_capacity_bytes", "max_inner_bytes", "downlink_gzip"} {
				actual, present := got[field]
				expected, supplied := want[field]
				if present != supplied || actual != expected {
					test.Errorf("%s = %v (present %t), want %v (present %t)", field, actual, present, expected, supplied)
				}
			}
		})
	}
}

func runDashboardScript(test *testing.T, checks string) {
	test.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		test.Skip("Node.js unavailable for embedded dashboard script")
	}
	markup, rest, found := strings.Cut(string(dashboardHTML), "<script>")
	script, _, closed := strings.Cut(rest, "</script>")
	if !found || !closed {
		test.Fatal("embedded dashboard has no script")
	}
	encodedMarkup, err := json.Marshal(markup)
	if err != nil {
		test.Fatal(err)
	}
	const setup = `
import assert from 'node:assert/strict';
function element() {
  return {style: {}, children: [], classList: {add() {}, remove() {}},
    addEventListener(event, listener) { this[event] = listener; },
    appendChild(child) { this.children.push(child); },
    replaceChildren(...children) { this.children = children; }};
}
const elements = new Map([...markup.matchAll(/id="([^"]+)"/g)].map(match => [match[1], element()]));
const get = name => elements.get(name);
const errors = {...element(), getAttribute: () => 'error'};
const document = {...element(), hidden: false, getElementById: get, createElement: element, createDocumentFragment: element, querySelectorAll: () => [errors]};
const timers = new Map();
const setTimeout = (callback, delay) => { timers.set(callback, delay); return callback; };
const clearTimeout = callback => timers.delete(callback);
const setInterval = setTimeout;
const clearInterval = clearTimeout;
const tick = () => new Promise(resolve => setImmediate(resolve));
async function fireTimer() {
  assert.equal(timers.size, 1);
  const [callback, delay] = timers.entries().next().value;
  assert.ok(delay > 0 && delay <= 15000);
  timers.delete(callback);
  callback();
  await tick();
}
async function hide(hidden) {
  document.hidden = hidden;
  document.visibilitychange();
  await tick();
}
const stats = {mode: {override: 'auto'}, effective_mode: 'broadband-dedup', image_slim_enabled: true,
  started_at: '2026-12-14T10:00:00Z', uptime_sec: 20, active_relay: 'local', total_requests: 2,
  stream_errors: 2, uncertain_requests: 1, warm_requests: 0, warm_saved_percent: 0, recent: []};
const relay = {ok: true, name: 'local', cache_bytes: 25165824, cache_chunks: 128, missing_reqs: 0, recipes_cached: 4,
  latency_ms: 32, cache_capacity_bytes: 33554432, max_inner_bytes: 10485760, downlink_gzip: false};
let modeOK = true;
let modeReply = {override: 'auto', effective_mode: 'broadband-dedup'};
let stall = '';
let stalledSignal;
let offline = false;
const calls = [];
const fetch = async (path, options) => {
  calls.push(path);
  if (offline) throw new Error('offline');
  if (stall && path.startsWith(stall)) {
    stalledSignal = options.signal;
    return new Promise((resolve, reject) => stalledSignal?.addEventListener('abort', () => reject(stalledSignal.reason)));
  }
  if (path.startsWith('/mode?')) return {ok: modeOK, status: modeOK ? 200 : 400, json: async () => modeReply};
  return {ok: true, json: async () => path === '/relay-health' ? {relays: [relay]} : JSON.parse(JSON.stringify(stats))};
};
`
	ctx, cancel := context.WithTimeout(test.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, node, "--input-type=module", "-")
	command.Stdin = strings.NewReader("const markup = " + string(encodedMarkup) + ";\n" + setup + script + checks)
	if output, err := command.CombinedOutput(); err != nil {
		test.Fatalf("dashboard script failed: %v\n%s", err, output)
	}
}

func TestDashboardRendering(test *testing.T) {
	runDashboardScript(test, `
await tick();
get('btnHealth').click();
await tick();
assert.equal(get('hzPctTxt').textContent, '75.0%');
assert.match(get('hzMetaSub').textContent, /Gzip.*关/);
assert.match(get('hzMetaSub').textContent, /10.00 MB/);
relay.cache_capacity_bytes = 268435456;
relay.downlink_gzip = true;
get('btnHealth').click();
await tick();
assert.equal(get('hzPctTxt').textContent, '9.4%');
assert.match(get('hzMetaSub').textContent, /Gzip.*开/);
delete relay.cache_capacity_bytes;
delete relay.max_inner_bytes;
delete relay.downlink_gzip;
get('btnHealth').click();
await tick();
assert.equal(get('hzPctTxt').textContent, '');
assert.equal(get('hzCapLbl').textContent, '');
assert.match(get('hzCacheMain').textContent, /24/);
assert.doesNotMatch(get('hzMetaSub').textContent, /Gzip|上限/);
assert.doesNotMatch(get('warmPctVal').textContent, /%/);
assert.match(get('slimModeVal').textContent, /未生效/);
assert.match(get('anomalySub').textContent, /流错误.*2.*不确定.*1/);
modeReply = {override: 'auto', effective_mode: 'bypass'};
get('modeSelect').change({target: {value: 'auto'}});
await tick();
assert.match(get('actionMsg').textContent, /auto.*broadband-dedup/);
modeOK = false;
get('modeSelect').value = 'satellite';
get('modeSelect').change({target: get('modeSelect')});
await tick();
assert.equal(get('modeSelect').value, 'auto');
assert.equal(get('modeSelect').disabled, false);
assert.doesNotMatch(get('actionMsg').textContent, /正在核对/);
stats.effective_mode = 'satellite';
stats.warm_requests = 1;
stats.recent = [{status: 200, via: 'relay:local', error: 'stream_read'}, {status: 200, via: 'relay:local'}];
get('btnRefresh').click();
await tick();
assert.match(get('slimModeVal').textContent, /有损已生效/);
assert.equal(get('warmPctVal').textContent, '0.0%');
errors.click({currentTarget: errors});
assert.equal(get('tableCount').textContent, '1 / 2 条');
assert.match(JSON.stringify(get('reqTbody').children), /stream_read/);
stats.image_slim_enabled = false;
stats.warm_requests = 0;
stats.warm_saved_percent = 95;
stats.recent = [];
get('btnRefresh').click();
await tick();
assert.match(get('slimModeVal').textContent, /关闭/);
assert.doesNotMatch(get('warmPctVal').textContent, /%/);
assert.equal(get('warmBar').style.width, '0.0%');
stats.recent = [{status: 200, via: 'relay:local'}];
get('btnRefresh').click();
await tick();
assert.match(JSON.stringify(get('reqTbody').children), /无匹配/);
`)
}

func TestDashboardPolling(test *testing.T) {
	runDashboardScript(test, `
await tick();
assert.equal(calls.length, 1);
await hide(true);
assert.equal(timers.size, 0);
await hide(false);
assert.equal(calls.length, 2);
stall = '/stats';
await fireTimer();
get('btnRefresh').click();
get('btnRefresh').click();
assert.equal(calls.length, 3);
await hide(true);
assert.ok(stalledSignal.aborted);
assert.equal(timers.size, 0);
await hide(false);
assert.equal(calls.length, 4);
await fireTimer();
assert.ok(stalledSignal.aborted);
assert.match(get('liveText').textContent, /离线/);
stall = '';
await fireTimer();
assert.match(get('liveText').textContent, /实时/);
assert.doesNotMatch(get('actionMsg').textContent, /失败|超时/);
get('btnPause').click();
await hide(true);
await hide(false);
assert.equal(timers.size, 0);
assert.equal(calls.length, 5);
get('btnRefresh').click();
await tick();
assert.equal(calls.length, 6);
assert.equal(timers.size, 0);
get('btnPause').click();
await tick();
assert.equal(calls.length, 7);
`)
}

func TestDashboardStaleHealth(test *testing.T) {
	runDashboardScript(test, `
await tick();
async function probe() {
  get('btnHealth').click();
  await tick();
  assert.equal(get('hzRelayChips').children.length, 1);
}
function assertCleared() {
  assert.equal(get('hzRelayChips').children.length, 0);
  assert.equal(get('hzPctTxt').textContent, '');
  assert.doesNotMatch(get('hzCacheMain').textContent, /24/);
  assert.doesNotMatch(get('hzMetaSub').textContent, /local/);
}
await probe();
stats.started_at = '2026-12-14T11:00:00Z';
get('modeSelect').change({target: {value: 'satellite'}});
await tick();
assertCleared();
assert.equal(calls.some(path => path.startsWith('/mode?')), false);
assert.equal(get('modeSelect').value, 'auto');
delete stats.started_at;
await fireTimer();
await probe();
stats.uptime_sec = 1;
await fireTimer();
assertCleared();
await probe();
offline = true;
await fireTimer();
assertCleared();
assert.equal(get('modeSelect').disabled, true);
assert.equal(get('btnHealth').disabled, true);
const before = calls.length;
get('modeSelect').change({target: {value: 'bypass'}});
get('btnHealth').click();
assert.equal(calls.length, before);
offline = false;
await fireTimer();
assert.equal(get('modeSelect').disabled, false);
assert.equal(get('btnHealth').disabled, false);
await probe();
stats.active_relay = 'other';
await fireTimer();
assertCleared();
await probe();
stall = '/relay-health';
get('btnHealth').click();
await tick();
await hide(true);
assert.ok(stalledSignal.aborted);
assert.equal(timers.size, 0);
await hide(false);
assert.equal(get('btnHealth').disabled, false);
stall = '/relay-health';
get('btnHealth').click();
await tick();
await fireTimer();
assert.ok(stalledSignal.aborted);
assertCleared();
assert.equal(get('btnHealth').disabled, false);
stall = '/mode';
get('modeSelect').change({target: {value: 'satellite'}});
await tick();
await fireTimer();
assert.ok(stalledSignal.aborted);
assert.equal(get('modeSelect').disabled, false);
assert.doesNotMatch(get('actionMsg').textContent, /正在核对/);
assert.equal(calls.filter(path => path.startsWith('/mode?')).length, 1);
`)
}
