package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func runHubUI(test *testing.T, checks string) {
	test.Helper()
	page, err := os.ReadFile("hub.html")
	if err != nil {
		test.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		test.Skip("Node.js unavailable for hub dashboard script")
	}
	markup, rest, found := strings.Cut(string(page), "<script>")
	script, _, closed := strings.Cut(rest, "</script>")
	if !found || !closed {
		test.Fatal("hub dashboard has no script")
	}
	encoded, err := json.Marshal(markup)
	if err != nil {
		test.Fatal(err)
	}
	const fixture = `
import assert from 'node:assert/strict';
function element(tag) {
  return {tag, children: [], style: {},
    addEventListener(name, handler) { this[name] = handler; },
    setAttribute(name, value) { this[name] = value; },
    append(...nodes) { this.children.push(...nodes); },
    replaceChildren(...nodes) { this.children = nodes; },
    set textContent(value) { this.children = [String(value)]; },
    get textContent() { return this.children.map(node => node.textContent ?? node).join(' '); },
    set innerHTML(value) { throw new Error('unexpected HTML injection'); }};
}
const elements = new Map([...markup.matchAll(/id="([^"]+)"/g)].map(match => [match[1], element('div')]));
const get = name => elements.get(name);
const text = name => get(name).textContent;
const find = (node, tag) => node.children.flatMap(child => typeof child === 'string' ? [] : child.tag === tag ? [child] : find(child, tag));
const document = {...element('document'), hidden: false, getElementById: get, createElement: element};
const timers = new Map();
const setTimeout = (callback, delay) => { timers.set(callback, delay); return callback; };
const clearTimeout = callback => timers.delete(callback);
const tick = () => new Promise(resolve => setImmediate(resolve));
async function fire(delay = 3000) {
  assert.equal(timers.size, 1);
  const [[callback, interval]] = timers;
  assert.equal(interval, delay);
  timers.delete(callback);
  callback();
  await tick();
}
async function hide(hidden) {
  document.hidden = hidden;
  document.visibilitychange();
  await tick();
}
const stats = {effective_mode: 'broadband-dedup', active_relay: 'HK', total_requests: 5, accelerated_requests: 3,
  total_raw_bytes: 8192, total_wire_bytes: 2048, downlink_raw_bytes: 512, downlink_wire_bytes: 512, passthrough_conns: 0,
  recent: [{path: '/old', time: '10:20:10', status: 200, via: 'direct-small'},
    {path: '/<img>', time: '10:20:15', status: 200, via: 'relay:HK', raw_bytes: 8192, wire_bytes: 2048, error: 'stream_read'}]};
const relay = {name: 'HK', ok: true, reqs: 912, raw_bytes: 65536, wire_bytes: 32768, latency_ms: 33};
const first = {name: '主通道', agents: ['Codex', 'A<B>'], proxy_port: 10001, admin_url: 'http://127.0.0.1:10002/',
  connections: 4, upstream_connections: 2, gateway: 'Magpie 已接入', stats,
  health: {checked_at: '2026-12-14T10:20:17Z', active_relay: 'HK', relays: [relay]}};
const second = {name: '备用', agents: [], proxy_port: 10003, admin_url: 'javascript:alert(1)',
  stats: {...stats, total_requests: 2, accelerated_requests: 1, total_raw_bytes: 2048, total_wire_bytes: 512, recent: []}};
let profiles = [first, second];
let stall = false, offline = false, hubPaused = false, pendingSignal;
const calls = [];
const fetch = async (url, options) => {
  calls.push([url, options.method || 'GET']);
  if (stall) {
    pendingSignal = options.signal;
    return new Promise((resolve, reject) => pendingSignal.addEventListener('abort', () => reject(pendingSignal.reason)));
  }
  return {ok: !offline, json: async () => ({profiles, paused: hubPaused})};
};
`
	ctx, cancel := context.WithTimeout(test.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, node, "--input-type=module", "-")
	command.Stdin = strings.NewReader("const markup = " + string(encoded) + ";\n" + fixture + script + "\n" + checks)
	if output, err := command.CombinedOutput(); err != nil {
		test.Fatalf("hub script failed: %v\n%s", err, output)
	}
}

func TestHubUILocalAndRelayTotals(test *testing.T) {
	runHubUI(test, `
await tick();
assert.equal(text('requests'), '7');
assert.equal(text('accelerated'), '4');
assert.match(text('upload'), /7\.5 KB/);
assert.match(text('uploadNote'), /75\.0%/);
assert.match(text('channels'), /主通道.*Codex.*A<B>.*Magpie 已接入/);
assert.match(text('channels'), /TokZip 4.*原上游 2/);
assert.deepEqual(find(get('channels'), 'a').map(link => link.href), ['http://127.0.0.1:10002/']);
assert.match(text('history'), /\/<img>.*stream_read.*\/old/);
assert.match(text('relays'), /HK.*912.*32\.0 KB/);
const details = find(get('channels'), 'details')[0];
details.open = true;
delete second.stats;
second.error = '无法读取统计';
relay.ok = false;
stats.total_wire_bytes = 8448;
await fire();
assert.equal(find(get('channels'), 'details')[0].open, true);
assert.equal(text('requests'), '5');
assert.equal(text('accelerated'), '3');
assert.match(text('scope'), /1\s*\/\s*2/);
assert.match(text('channels'), /无法读取统计/);
assert.match(text('uploadLabel'), /多传/);
assert.match(text('upload'), /256 B/);
assert.doesNotMatch(text('relays'), /912|32\.0 KB/);
delete first.stats;
delete first.health;
await fire();
assert.equal(text('requests'), '—');
assert.equal(text('accelerated'), '—');
assert.doesNotMatch(text('requestNote'), /— 个/);
assert.doesNotMatch(text('history'), /stream_read/);
`)
}

func TestHubUIEmptyChannels(test *testing.T) {
	runHubUI(test, `
await tick();
profiles = [first];
stats.recent = [];
await fire();
assert.match(text('history'), /结束|完成/);
Object.assign(stats, {total_requests: 0, accelerated_requests: 0, total_raw_bytes: 0, total_wire_bytes: 0});
await fire();
assert.match(text('history'), /已连接|已接入/);
assert.equal(text('upload'), '—');
assert.doesNotMatch(text('uploadNote'), /%|NaN|Infinity/);
assert.equal(text('accelerated'), '0');
assert.match(text('relays'), /912/);
delete first.connections;
delete first.upstream_connections;
delete first.gateway;
await fire();
assert.match(text('history'), /接入/);
stats.effective_mode = 'bypass';
await fire();
assert.match(text('history'), /旁路/);
stats.passthrough_conns = 9;
await fire();
assert.match(text('history'), /透传.*9/);
stats.effective_mode = 'satellite';
await fire();
assert.match(text('history'), /透传.*9/);
assert.doesNotMatch(text('history'), /旁路|未接入/);
`)
}

func TestHubUIPolling(test *testing.T) {
	runHubUI(test, `
await tick();
assert.deepEqual(calls, [['/api/status', 'GET']]);
stall = true;
await fire();
get('refresh').click();
get('refresh').click();
assert.equal(calls.length, 2);
await hide(true);
assert.equal(pendingSignal.aborted, true);
assert.equal(timers.size, 0);
await hide(false);
assert.equal(calls.length, 3);
await fire(7000);
assert.equal(pendingSignal.aborted, true);
assert.match(text('live'), /失败|超时/);
stall = false;
offline = true;
await fire();
assert.match(text('live'), /失败/);
assert.match(text('notice'), /快照/);
assert.equal(get('notice').hidden, false);
offline = false;
await fire();
assert.match(text('live'), /实时|自动刷新/);
assert.equal(get('notice').hidden, true);
get('pause').click();
await hide(true);
await hide(false);
assert.match(text('live'), /暂停/);
assert.equal(timers.size, 0);
assert.equal(calls.length, 5);
get('pause').click();
await tick();
assert.equal(calls.length, 6);
assert.equal(timers.size, 1);
`)
}

func TestHubUIPauseAndUpstreamHint(test *testing.T) {
	runHubUI(test, `
await tick();
first.name = 'Antigravity';
first.agents = ['Antigravity'];
delete first.gateway;
first.connections = 0;
await fire();
assert.match(text('channels'), /下次正常重开 Antigravity 后复查/);
assert.equal(text('accelerated'), '4');
first.connections = 1;
hubPaused = true;
delete first.health;
await fire();
assert.doesNotMatch(text('channels'), /重开 Antigravity/);
assert.match(text('hubPause'), /加速已暂停.*重新打开统一入口/);
assert.equal(get('hubPause').hidden, false);
assert.match(text('live'), /自动刷新/);
assert.match(text('relays'), /暂停/);
assert.doesNotMatch(text('channels'), /有加速记录/);
assert.equal(text('accelerated'), '4');
hubPaused = false;
await fire();
assert.equal(get('hubPause').hidden, true);
assert.match(text('channels'), /有加速记录/);
`)
}

func TestHubUILateAdminAndWarningWithStats(test *testing.T) {
	runHubUI(test, `
const address = first.admin_url;
delete first.admin_url;
delete first.stats;
profiles = [first];
await tick();
assert.equal(find(get('channels'), 'a').length, 0);
first.admin_url = address;
first.stats = stats;
first.error = '证书未受信任，当前仅透传';
await fire();
assert.deepEqual(find(get('channels'), 'a').map(link => link.href), [address]);
assert.equal(text('requests'), '5');
assert.match(text('channels'), /证书未受信任，当前仅透传/);
assert.doesNotMatch(text('channels'), /有加速记录/);
delete first.error;
await fire();
assert.doesNotMatch(text('channels'), /证书未受信任/);
assert.match(text('channels'), /有加速记录/);
`)
}
