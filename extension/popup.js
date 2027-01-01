import { connectionProblem, connectionState, HOST, TITLE } from './shared.js';

const api = globalThis.browser ?? globalThis.chrome;
const problem = document.getElementById('problem');
const state = document.getElementById('state');

const title = await api.action.getTitle({});
const badge = await api.action.getBadgeText({});
if (badge === '!') {
  problem.textContent = title;
  problem.hidden = false;
  await api.action.setBadgeText({ text: '' });
  await api.action.setTitle({ title: TITLE });
}

if (api.storage) {
  const takeover = document.getElementById('takeover');
  takeover.checked = (await api.storage.local.get({ takeover: true })).takeover;
  takeover.addEventListener('change', () => void api.storage.local.set({ takeover: takeover.checked }));
  for (const id of ['takeover-row', 'takeover-hint']) document.getElementById(id).hidden = false;
} else {
  // GoDownloader has renewed these files, but the browser still runs the old version without the new permissions.
  document.getElementById('restart').hidden = false;
}

try {
  state.textContent = connectionState(await api.runtime.sendNativeMessage(HOST, { v: 1, type: 'ping' }));
} catch (reason) {
  state.textContent = connectionProblem(reason?.message);
}
