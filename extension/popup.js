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

try {
  state.textContent = connectionState(await api.runtime.sendNativeMessage(HOST, { v: 1, type: 'ping' }));
} catch (reason) {
  state.textContent = connectionProblem(reason?.message);
}
