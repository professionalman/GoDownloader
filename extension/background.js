import { connectionProblem, HOST, MENU, requestFor, TITLE } from './shared.js';

const api = globalThis.browser ?? globalThis.chrome;

api.runtime.onInstalled.addListener(async () => {
  await api.contextMenus.removeAll();
  for (const entry of MENU) api.contextMenus.create(entry);
});

api.contextMenus.onClicked.addListener(async (info) => {
  const { request, error } = requestFor(info);
  if (error) return showProblem(error);
  await show('…', '#64748b', 'Passing the download to GoDownloader');
  try {
    const answer = await api.runtime.sendNativeMessage(HOST, request);
    if (!answer?.ok) return showProblem(answer?.error || connectionProblem());
  } catch (reason) {
    return showProblem(connectionProblem(reason?.message));
  }
  await show('✓', '#16a34a', TITLE);
  reset = setTimeout(() => void show('', '#16a34a', TITLE), 4000);
});

let reset;

async function show(badge, color, title) {
  clearTimeout(reset); // it belongs to an earlier click
  await api.action.setBadgeBackgroundColor({ color });
  await api.action.setBadgeText({ text: badge });
  await api.action.setTitle({ title });
}

/** The popup shows the title. Where it cannot open by itself, the badge asks the user to open it. */
async function showProblem(text) {
  await show('!', '#dc2626', text);
  try {
    await api.action.openPopup();
  } catch {
    // Not possible in this browser or at this moment.
  }
}
