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
			payload := `{"ok":true,"cache_bytes":25165824,"reqs":19,"raw_bytes":4096,"wire_bytes":1024` + fixture.fields + `}`
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/healthz" {
					http.NotFound(writer, request)
					return
				}
				_, _ = io.WriteString(writer, payload)
			}))
			defer server.Close()
			relay := &relayRuntime{profile: RelayProfile{RelayURL: server.URL + "/v1/relay"}, fastClients: []*http.Client{server.Client()}}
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
			for _, field := range []string{"ok", "cache_bytes", "cache_capacity_bytes", "max_inner_bytes", "downlink_gzip", "reqs", "raw_bytes", "wire_bytes"} {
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
let now = 1000000;
Date.now = () => now;
async function fireTimer(delay = 2000) {
  const matching = [...timers].filter(([, interval]) => interval === delay);
  assert.equal(matching.length, 1, 'expected one timer at ' + delay + 'ms, have ' + [...timers.values()]);
  const [[callback]] = matching;
  now += delay;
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
  stream_errors: 2, uncertain_requests: 1, warm_requests: 0, warm_raw_bytes: 0, warm_wire_bytes: 0,
  warm_saved_percent: 0, header_dedup_hits: 0, recent: []};
const relay = {ok: true, name: 'local', cache_bytes: 25165824, cache_chunks: 128, missing_reqs: 0, recipes_cached: 4,
  latency_ms: 32, cache_capacity_bytes: 33554432, max_inner_bytes: 10485760, downlink_gzip: false,
  reqs: 19, raw_bytes: 4096, wire_bytes: 1024};
const health = {relays: [relay], checked_at: '2026-12-14T10:00:20Z'};
let modeOK = true;
let modeReply = {override: 'auto', effective_mode: 'broadband-dedup'};
let stall = '';
let stalledSignal;
let offline = false;
const calls = [];
const statsCount = () => calls.filter(path => path === '/stats?limit=200').length;
const healthCount = () => calls.filter(path => path === '/relay-health').length;
const fetch = async (path, options) => {
  calls.push(path);
  if (offline) throw new Error('offline');
  if (stall && path.startsWith(stall)) {
    stalledSignal = options.signal;
    return new Promise((resolve, reject) => stalledSignal?.addEventListener('abort', () => reject(stalledSignal.reason)));
  }
  if (path.startsWith('/mode?')) return {ok: modeOK, status: modeOK ? 200 : 400, json: async () => modeReply};
  return {ok: true, json: async () => path === '/relay-health' ? {...health, active_relay: stats.active_relay} : JSON.parse(JSON.stringify(stats))};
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
stats.image_slim_broadband = true;
get('btnRefresh').click();
await tick();
assert.match(get('slimModeVal').textContent, /有损已生效/);
stats.image_slim_active = false;
get('btnRefresh').click();
await tick();
assert.match(get('slimModeVal').textContent, /未生效/);
stats.image_slim_active = true;
stats.image_slim_broadband = false;
get('btnRefresh').click();
await tick();
assert.match(get('slimModeVal').textContent, /有损已生效/);
delete stats.image_slim_active;
get('btnRefresh').click();
await tick();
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
Object.assign(stats, {warm_requests: 1, warm_raw_bytes: 100, warm_wire_bytes: 100, warm_saved_percent: 0,
  header_dedup_hits: 0, recent: [{status: 200, via: 'relay:local', error: 'stream_read'}, {status: 200, via: 'relay:local'}]});
get('btnRefresh').click();
await tick();
assert.match(get('slimModeVal').textContent, /有损已生效/);
assert.equal(get('warmPctVal').textContent, '0.0%');
errors.click({currentTarget: errors});
assert.equal(get('tableCount').textContent, '1 / 2 条');
assert.match(JSON.stringify(get('reqTbody').children), /stream_read/);
stats.image_slim_enabled = false;
Object.assign(stats, {warm_requests: 0, warm_raw_bytes: 0, warm_wire_bytes: 0, warm_saved_percent: 95,
  header_dedup_hits: 0, recent: []});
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

func TestDashboardWarmCacheStates(test *testing.T) {
	runDashboardScript(test, `
await tick();
assert.match(markup, /正文热缓存对比/);
assert.match(markup, /0 次正文命中/);
assert.match(markup, /正文块命中 \/ Recipe差分 \/ Header 去重/);

Object.assign(stats, {
  total_raw_bytes: 13415840, total_wire_bytes: 5924319, saved_bytes: 7491521, saved_percent: 55.840864,
  accelerated_requests: 520, warm_requests: 492, warm_raw_bytes: 0, warm_wire_bytes: 55605,
  warm_saved_percent: 0, header_dedup_hits: 492, recipe_delta_hits: 0
});
await fireTimer();
assert.equal(get('warmCountTag').textContent, '0 次正文命中');
assert.equal(get('warmPctVal').textContent, '—');
assert.equal(get('warmBarTxt').textContent, '—');
assert.equal(get('warmBytesSub').textContent, '暂无正文热缓存命中 · Header 去重 492 次');
assert.match(get('dedupSub').textContent, /Header 去重: 492/);
assert.equal(get('overallVsVal').textContent, '总 55.8%');

Object.assign(stats, {
  warm_requests: 2, warm_raw_bytes: 2048, warm_wire_bytes: 512, warm_saved_percent: 75,
  header_dedup_hits: 2
});
await fireTimer();
assert.equal(get('warmCountTag').textContent, '2 次正文命中');
assert.equal(get('warmPctVal').textContent, '75.0%');
assert.equal(get('warmBarTxt').textContent, '75%');
assert.equal(get('warmBytesSub').textContent, '2.0 KB -> 512 B');
assert.match(get('dedupSub').textContent, /Header 去重: 2/);

Object.assign(stats, {
  warm_requests: 0, warm_raw_bytes: 0, warm_wire_bytes: 0, warm_saved_percent: 95,
  header_dedup_hits: 0
});
await fireTimer();
assert.equal(get('warmCountTag').textContent, '0 次正文命中');
assert.equal(get('warmPctVal').textContent, '—');
assert.equal(get('warmBarTxt').textContent, '—');
assert.equal(get('warmBytesSub').textContent, '暂无正文热缓存命中');
assert.doesNotMatch(get('warmPctVal').textContent, /%/);
`)
}

func TestDashboardPolling(test *testing.T) {
	runDashboardScript(test, `
await tick();
assert.equal(statsCount(), 1);
assert.equal(healthCount(), 1);
await hide(true);
assert.equal(timers.size, 0);
assert.equal(get('hzRelayChips').children.length, 0);
await hide(false);
assert.equal(statsCount(), 2);
assert.equal(healthCount(), 2);
stall = '/stats';
await fireTimer();
get('btnRefresh').click();
get('btnRefresh').click();
assert.equal(statsCount(), 3);
await hide(true);
assert.ok(stalledSignal.aborted);
assert.equal(timers.size, 0);
await hide(false);
assert.equal(statsCount(), 4);
await fireTimer(5000);
assert.ok(stalledSignal.aborted);
assert.match(get('liveText').textContent, /离线/);
stall = '';
await fireTimer();
assert.match(get('liveText').textContent, /实时/);
assert.doesNotMatch(get('actionMsg').textContent, /失败|超时/);
assert.equal(healthCount(), 3);
get('btnPause').click();
assert.equal(get('hzRelayChips').children.length, 0);
await hide(true);
await hide(false);
assert.equal(timers.size, 0);
assert.equal(statsCount(), 5);
get('btnRefresh').click();
await tick();
assert.equal(statsCount(), 6);
assert.equal(healthCount(), 3);
assert.equal(timers.size, 0);
get('btnPause').click();
await tick();
assert.equal(statsCount(), 7);
assert.equal(healthCount(), 4);
`)
}

func TestDashboardIndependentHealthPolling(test *testing.T) {
	runDashboardScript(test, `
await tick();
assert.equal(healthCount(), 1);
for (let round = 0; round < 14; round++) await fireTimer();
assert.equal(healthCount(), 1);
stall = '/relay-health';
await fireTimer();
assert.equal(healthCount(), 2);
assert.equal(get('btnHealth').disabled, true);
get('btnHealth').click();
get('btnHealth').click();
stats.total_requests = 3;
stats.recent = [{path: '/responses', status: 200, via: 'relay:local'}];
await fireTimer();
assert.equal(statsCount(), 17);
assert.equal(get('tableCount').textContent, '1 / 1 条');
assert.equal(healthCount(), 2);
assert.equal(stalledSignal.aborted, false);
offline = true;
await fireTimer();
assert.equal(stalledSignal.aborted, true);
assert.equal(get('hzReqCount').textContent, '—');
assert.match(get('liveText').textContent, /离线/);
offline = false;
await fireTimer();
assert.equal(healthCount(), 3);
stats.started_at = '2026-12-14T11:00:00Z';
await fireTimer();
assert.equal(stalledSignal.aborted, true);
stall = '';
await fireTimer();
assert.equal(healthCount(), 4);
assert.match(get('hzReqCount').textContent, /19/);
`)
}

func TestDashboardSeparateRelayAndLocalSamples(test *testing.T) {
	runDashboardScript(test, `
await tick();
assert.match(get('hzReqCount').textContent, /19/);
assert.equal(get('hzRawBytes').textContent, '4.0 KB');
assert.equal(get('hzWireBytes').textContent, '1.0 KB');
assert.match(get('hzSaved').textContent, /3\.0 KB.*75\.0%/);
assert.match(get('reqCountTag').textContent, /0 \/ 2/);
assert.equal(get('tableCount').textContent, '0 / 0 条');
const emptyMessage = () => get('reqTbody').children[0].children[0].textContent;
assert.match(emptyMessage(), /结束|完成/);
stats.total_requests = 0;
stats.active_relay = '';
stats.effective_mode = 'bypass';
stats.passthrough_conns = 0;
await fireTimer();
assert.match(emptyMessage(), /旁路.*bypass/);
assert.match(emptyMessage(), /接入/);
assert.doesNotMatch(get('savedPctVal').textContent, /%/);
assert.doesNotMatch(get('ampVal').textContent, /x/);
await fireTimer();
assert.match(get('hzScope').textContent, /local.*未使用/);
assert.match(get('hzReqCount').textContent, /19/);
assert.equal(get('tableCount').textContent, '0 / 0 条');
stats.passthrough_conns = 7;
await fireTimer();
assert.match(emptyMessage(), /透传.*7/);
assert.doesNotMatch(emptyMessage(), /接入/);
stats.effective_mode = 'metered';
await fireTimer();
assert.match(emptyMessage(), /透传.*7/);
assert.doesNotMatch(emptyMessage(), /bypass/);
stats.passthrough_conns = 0;
await fireTimer();
assert.match(emptyMessage(), /接入/);
relay.raw_bytes = 0;
relay.wire_bytes = 0;
relay.reqs = 0;
get('btnHealth').click();
await tick();
assert.doesNotMatch(get('hzSaved').textContent, /%|NaN|Infinity/);
relay.raw_bytes = 512;
relay.wire_bytes = 768;
relay.reqs = 1;
get('btnHealth').click();
await tick();
assert.match(get('hzSaved').textContent, /多传.*256 B/);
relay.ok = false;
get('btnHealth').click();
await tick();
assert.equal(get('hzReqCount').textContent, '—');
assert.equal(get('hzRawBytes').textContent, '—');
assert.equal(get('hzWireBytes').textContent, '—');
assert.equal(get('hzSaved').textContent, '—');
assert.match(get('liveText').textContent, /实时/);
`)
}

func TestDashboardRelayDialAndProxyDetection(test *testing.T) {
	runDashboardScript(test, `
await tick();
Object.assign(stats, {active_relay: 'test-relay', relay_dial: 'direct', upstream_direct: false,
  proxy_detection_enabled: false, active_proxy_host: 'stale.example', direct_small_requests: 1,
  recent: [{path: '/responses', status: 200, via: 'direct-small'}]});
await fireTimer();
assert.equal(get('relayVal').textContent, 'test-relay');
assert.match(get('relayDialVal').textContent, /直连.*不随节点切换/);
assert.equal(get('proxyHostVal').textContent, '未启用');
assert.match(get('healthSub1').textContent, /小包.*中继.*1/);
const small = get('reqTbody').children[0].children[0].children[1].children[0];
assert.match(small.textContent, /小包.*中继/);
assert.doesNotMatch(small.textContent, /直连/);
assert.match(small.title, /direct-small.*上游/);
Object.assign(stats, {relay_dial: 'socks5', upstream_direct: true, proxy_detection_enabled: true, active_proxy_host: 'proxy.example'});
await fireTimer();
assert.equal(get('relayDialVal').textContent, 'SOCKS5');
assert.equal(get('proxyHostVal').textContent, 'proxy.example');
stats.active_proxy_host = '';
await fireTimer();
assert.match(get('proxyHostVal').textContent, /待识别|尚未识别/);
Object.assign(stats, {relay_dial: '', active_relay: '', effective_mode: 'bypass'});
await fireTimer();
assert.equal(get('relayDialVal').textContent, '—');
assert.equal(get('relayVal').textContent, '未选用');
delete stats.relay_dial;
delete stats.proxy_detection_enabled;
Object.assign(stats, {active_relay: 'legacy', active_proxy_host: 'legacy.example'});
await fireTimer();
assert.equal(get('proxyHostVal').textContent, 'legacy.example');
assert.equal(get('relayDialVal').textContent, '未提供');
stats.active_proxy_host = '';
await fireTimer();
assert.equal(get('proxyHostVal').textContent, '未提供');
`)
}

func TestDashboardRelayFallbackDial(test *testing.T) {
	runDashboardScript(test, `
await tick();
Object.assign(stats, {relay_dial: 'direct', relay_fallback_enabled: true, relay_fallback_active: false});
await fireTimer();
assert.equal(get('relayDialVal').textContent, '直连优先');
stats.relay_fallback_active = true;
await fireTimer();
assert.equal(get('relayDialVal').textContent, '上次拨号经备用 SOCKS5');
stats.relay_fallback_enabled = false;
await fireTimer();
assert.equal(get('relayDialVal').textContent, '直连 · 不随节点切换');
Object.assign(stats, {relay_dial: 'socks5', relay_fallback_enabled: true});
await fireTimer();
assert.equal(get('relayDialVal').textContent, 'SOCKS5');
stats.active_relay = '';
await fireTimer();
assert.equal(get('relayDialVal').textContent, '—');
`)
}

func TestDashboardRetiresHealthAfterEgressChange(test *testing.T) {
	runDashboardScript(test, `
await tick();
Object.assign(stats, {relay_dial: 'direct', relay_fallback_enabled: true, relay_fallback_active: false,
  proxy_detection_enabled: true, active_proxy_host: 'first.example'});
Object.assign(relay, {ok: false, error: 'old route failed'});
get('btnHealth').click();
await tick();
assert.equal(get('hzMetaSub').textContent, 'old route failed');
const before = healthCount();
stall = '/relay-health';
stats.relay_fallback_active = true;
await fireTimer();
assert.doesNotMatch(get('hzMetaSub').textContent, /old route failed/);
assert.equal(healthCount(), before + 1);
const previousProbe = stalledSignal;
stats.active_proxy_host = 'second.example';
stall = '';
relay.ok = true;
await fireTimer();
assert.equal(previousProbe.aborted, true);
assert.equal(healthCount(), before + 2);
assert.match(get('hzCacheMain').textContent, /24/);
await fireTimer();
assert.equal(healthCount(), before + 2);
`)
}

func TestDashboardPassthroughBytesSeparateFromHTTPSamples(test *testing.T) {
	runDashboardScript(test, `
await tick();
Object.assign(stats, {total_requests: 0, effective_mode: 'bypass', active_relay: '', passthrough_conns: 4,
  passthrough_up_bytes: 2048, passthrough_down_bytes: 1048576, total_raw_bytes: 0, total_wire_bytes: 0});
await fireTimer();
assert.equal(get('passCount').textContent, '4');
assert.equal(get('passUp').textContent, '2.0 KB');
assert.equal(get('passDown').textContent, '1.00 MB');
assert.match(get('savedPctVal').textContent, /透传/);
assert.doesNotMatch(get('savedPctVal').textContent, /%/);
assert.doesNotMatch(get('rawWireSub').textContent, /KB|MB/);
assert.equal(get('tableCount').textContent, '0 / 0 条');
const empty = get('reqTbody').children[0].children[0].textContent;
assert.match(empty, /透传.*4.*明细/);
assert.doesNotMatch(empty, /只统计连接数/);
Object.assign(stats, {total_requests: 1, total_raw_bytes: 1024, total_wire_bytes: 512, saved_bytes: 512, saved_percent: 50});
await fireTimer();
assert.equal(get('savedPctVal').textContent, '50.0%');
assert.equal(get('savedMbVal').textContent, '512 B');
assert.equal(get('passUp').textContent, '2.0 KB');
stats.passthrough_down_bytes = 0;
await fireTimer();
assert.equal(get('passDown').textContent, '0 B');
delete stats.passthrough_down_bytes;
delete stats.passthrough_up_bytes;
await fireTimer();
assert.equal(get('passUp').textContent, '—');
assert.equal(get('passDown').textContent, '—');
assert.equal(get('passCount').textContent, '4');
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
  assert.equal(get('hzReqCount').textContent, '—');
  assert.equal(get('hzSaved').textContent, '—');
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
stall = '';
await hide(false);
assert.equal(get('btnHealth').disabled, false);
stall = '/relay-health';
get('btnHealth').click();
await tick();
await fireTimer(10000);
assert.ok(stalledSignal.aborted);
assertCleared();
assert.match(get('hzMetaSub').textContent, /超时/);
assert.match(get('liveText').textContent, /实时/);
assert.equal(get('btnHealth').disabled, false);
stall = '/mode';
get('modeSelect').change({target: {value: 'satellite'}});
await tick();
await fireTimer(10000);
assert.ok(stalledSignal.aborted);
assert.equal(get('modeSelect').disabled, false);
assert.doesNotMatch(get('actionMsg').textContent, /正在核对/);
assert.equal(calls.filter(path => path.startsWith('/mode?')).length, 1);
`)
}
