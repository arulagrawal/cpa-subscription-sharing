// Runs the console page the way a browser does: the real inline script, a stubbed
// DOM, and the JSON the plugin's state route and OMC's API return. The assertions
// read the rendered HTML, so they fail when the page shows the wrong name.
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const html = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];

const PAGE_URL = 'https://omc.test/api/v1/plugin-host/v0/resource/plugins/cpa-subscription-sharing/console';
const CLIENT_KEY = 'sk-arul-kedaya-claude-pi';
const CLAUDE_ONE = 'd48f383f7787bcc7';
const CLAUDE_TWO = '00794ff9dee7200d';
const COMPAT = 'c322818c0e87d3a0';

// The page hashes a client key the same way CPA does.
const scope = createHash('sha256').update('cli-proxy-api:caller-scope:v1\0' + CLIENT_KEY).digest('hex');

function connection(fields) {
  return Object.assign({
    disabled: false, unavailable: false, can_share: false,
    others_five_hour: 50, others_weekly: 25,
  }, fields);
}

const CONNECTIONS = [
  connection({ auth_index: CLAUDE_ONE, name: 'claude:apikey:535ebe24771f', label: 'API key 535ebe24', provider: 'claude', provider_label: 'Claude', kind: 'api_key' }),
  connection({ auth_index: CLAUDE_TWO, name: 'claude:apikey:fd44851c2033', label: 'API key fd44851c', provider: 'claude', provider_label: 'Claude', kind: 'api_key' }),
  connection({ auth_index: COMPAT, name: 'openai-compatibility:kedaya:148acba0807f', label: 'kedaya', provider: 'openai-compatible-kedaya', provider_label: 'OpenAI-compatible', kind: 'api_key' }),
  connection({ auth_index: 'f00dbabe12345678', name: 'arulagrawal@gmail.com.json', label: 'arulagrawal@gmail.com', email: 'arulagrawal@gmail.com', provider: 'antigravity', provider_label: 'Antigravity', kind: 'oauth', can_share: true }),
];

function state(primary, connections = CONNECTIONS) {
  return {
    revision: 7,
    fail_closed_empty_caller_scope: true,
    quota_max_age_minutes: 15,
    keys: { [scope]: { label: 'sk-arul-••••••••e-pi', primary: primary, shared: [] } },
    connections: connections,
    usage: {},
    usage_window_hours: 168,
  };
}

function provider(fields) {
  return Object.assign({ disabled: false, key_configured: true, protocol: 'Anthropic Messages' }, fields);
}

function memoryStorage() {
  const items = new Map();
  return {
    getItem: (key) => (items.has(key) ? items.get(key) : null),
    setItem: (key, value) => { items.set(key, String(value)); },
    removeItem: (key) => { items.delete(key); },
  };
}

function routeFetch(routes) {
  return (url) => {
    const target = String(url);
    const path = target.startsWith('http') ? new URL(target).pathname : target.split('?')[0];
    for (const [suffix, payload] of Object.entries(routes)) {
      if (!path.endsWith(suffix)) continue;
      const status = payload === undefined ? 404 : 200;
      const text = payload === undefined ? '{"error":"not found"}' : JSON.stringify(payload);
      return Promise.resolve({ ok: status < 400, status, text: () => Promise.resolve(text), json: () => Promise.resolve(JSON.parse(text)) });
    }
    throw new Error('unrouted request: ' + target);
  };
}

const PLUGIN_STATE = '/v0/management/cpa-subscription-sharing/state';
const CLIENT_KEYS = '/v8/management/config/access/api-keys';
const OMC_KEYS = '/management/api-keys';
const OMC_PROVIDERS = '/management/providers';

function routes(providers, primary = [CLAUDE_ONE, CLAUDE_TWO], connections = CONNECTIONS) {
  return {
    [PLUGIN_STATE]: state(primary, connections),
    [CLIENT_KEYS]: { 'api-keys': [CLIENT_KEY] },
    [OMC_KEYS]: { keys: [] },
    [OMC_PROVIDERS]: providers,
  };
}

// mount() runs the page and resolves once its load promise chain has rendered.
async function mount(table) {
  const app = { innerHTML: '', addEventListener() {} };
  const root = { style: { setProperty() {}, removeProperty() {} }, getAttribute: () => null, setAttribute() {} };
  const document = {
    URL: PAGE_URL,
    documentElement: root,
    head: null,
    hidden: false,
    activeElement: null,
    getElementById: (id) => (id === 'app' ? app : null),
    addEventListener() {},
    querySelector: () => null,
  };
  const sessionStorage = memoryStorage();
  sessionStorage.setItem('cpa-subscription-sharing:key', 'management-key');
  const window = {
    document,
    localStorage: memoryStorage(),
    sessionStorage,
    location: new URL(PAGE_URL),
    matchMedia: () => ({ matches: false, addEventListener() {} }),
  };
  window.parent = window;
  window.top = window;
  const context = vm.createContext({
    window,
    document,
    sessionStorage,
    location: window.location,
    fetch: routeFetch(table),
    URL,
    TextEncoder,
    console,
    navigator: { language: 'en' },
    setTimeout,
    clearTimeout,
    setInterval: () => 0,
    MutationObserver: class { observe() {} },
  });
  vm.runInContext(script, context);
  await new Promise((resolve) => setTimeout(resolve, 20));
  return app.innerHTML;
}

test('names an API-key connection from the provider name OMC shows', async () => {
  const rendered = await mount(routes({ providers: [
    provider({ id: 'claude-0', family: 'claude', name: 'Anthropic Claude', auth_index: CLAUDE_ONE }),
    provider({ id: 'claude-1', family: 'claude', name: 'kedaya-claude', auth_index: CLAUDE_TWO }),
  ] }));

  assert.match(rendered, /<span class="chip-text">Anthropic Claude<\/span>/);
  assert.match(rendered, /<span class="chip-text">kedaya-claude<\/span>/);
  assert.doesNotMatch(rendered, /API key 535ebe24/);
  assert.doesNotMatch(rendered, /API key fd44851c/);
});

test('names a compatible provider from OMC and keeps its family badge', async () => {
  const rendered = await mount(routes({ providers: [
    provider({ id: 'openai-0', family: 'openai-compatibility', name: 'kedaya', auth_indexes: [COMPAT] }),
  ] }, [COMPAT]));

  assert.match(rendered, /<span class="chip-provider">OpenAI-compatible<\/span><span class="chip-text">kedaya<\/span>/);
});

test('numbers the keys of one multi-key provider', async () => {
  const rendered = await mount(routes({ providers: [
    provider({ id: 'claude-0', family: 'claude', name: 'Anthropic Claude', auth_index: CLAUDE_ONE, auth_indexes: [CLAUDE_ONE, CLAUDE_TWO] }),
  ] }));

  assert.match(rendered, /<span class="chip-text">Anthropic Claude #1<\/span>/);
  assert.match(rendered, /<span class="chip-text">Anthropic Claude #2<\/span>/);
});

test('keeps two connections of the same provider name apart', async () => {
  const rendered = await mount(routes({ providers: [
    provider({ id: 'claude-0', family: 'claude', name: 'Anthropic Claude', auth_index: CLAUDE_ONE }),
    provider({ id: 'claude-1', family: 'claude', name: 'Anthropic Claude', auth_index: CLAUDE_TWO }),
  ] }));

  assert.match(rendered, /<span class="chip-text">Anthropic Claude d48f38<\/span>/);
  assert.match(rendered, /<span class="chip-text">Anthropic Claude 00794f<\/span>/);
});

test('falls back to the digest label when no provider names the connection', async () => {
  const rendered = await mount(routes(undefined));

  assert.match(rendered, /<span class="chip-provider">Claude<\/span><span class="chip-text">API key 535ebe24<\/span>/);
  assert.match(rendered, /<span class="chip-provider">Claude<\/span><span class="chip-text">API key fd44851c<\/span>/);
});

test('falls back to the digest label when two providers claim one connection', async () => {
  const rendered = await mount(routes({ providers: [
    provider({ id: 'claude-0', family: 'claude', name: 'Anthropic Claude', auth_index: CLAUDE_ONE }),
    provider({ id: 'claude-9', family: 'claude', name: 'duplicate claim', auth_index: CLAUDE_ONE }),
  ] }, [CLAUDE_ONE]));

  assert.match(rendered, /<span class="chip-text">API key 535ebe24<\/span>/);
});

test('badges every credential provider CPA can report', async () => {
  const families = [
    ['claude', 'Claude'], ['codex', 'Codex'], ['gemini', 'Gemini'], ['gemini-cli', 'Gemini CLI'],
    ['gemini-interactions', 'Gemini Interactions'], ['interactions', 'Interactions'], ['vertex', 'Vertex'],
    ['xai', 'xAI'], ['meta', 'Meta'], ['openai', 'OpenAI'], ['openai-response', 'OpenAI Responses'],
    ['antigravity', 'Antigravity'], ['aistudio', 'AI Studio'], ['copilot', 'Copilot'], ['devin', 'Devin'],
    ['kimi', 'Kimi'],
  ];
  const connections = families.map(([provider, label], index) => connection({
    auth_index: 'index' + index, name: provider + ':apikey:' + index, label: 'API key ' + index,
    provider: provider, provider_label: label, kind: 'api_key',
  }));
  const rendered = await mount(routes(undefined, connections.map((c) => c.auth_index), connections));

  families.forEach(([, label]) => assert.match(rendered, new RegExp('<span class="chip-provider">' + label + '</span>')));
});

test('badges a provider a plugin registers under the plugin\'s own casing', async () => {
  const connections = [connection({
    auth_index: 'plugin', name: 'plugin:apikey:1', label: 'API key 1',
    provider: 'openrouter', provider_label: 'OpenRouter', kind: 'api_key',
  })];
  const rendered = await mount(routes(undefined, ['plugin'], connections));

  assert.match(rendered, /<span class="chip-provider">OpenRouter<\/span>/);
});
