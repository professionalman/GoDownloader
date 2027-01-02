import { connectionProblem, GIVE_UP_AFTER, HOST, isNotConnected, MENU, requestFor, takeRequest, TITLE } from './shared.js';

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
  await showAdded();
});

// The browser asks for a file name here. Until it has the answer, it loads the file but does not finish the download.
// Firefox does not have this event.
api.downloads?.onDeterminingFilename?.addListener((item, suggest) => {
  takeOver(item)
    .catch(() => false)
    .then((taken) => { if (!taken) suggest(); });
  return true; // the answer comes later
});

/** Passes a download on to GoDownloader. Returns false when the browser keeps it; the user then notices nothing. */
async function takeOver(item) {
  const giveUp = Date.now() + GIVE_UP_AFTER;
  const request = takeRequest(item);
  if (!request) return false;
  const { takeover } = await before(giveUp, api.storage.local.get({ takeover: true }));
  if (!takeover) return false;
  let answer;
  try {
    answer = await before(giveUp, api.runtime.sendNativeMessage(HOST, request));
  } catch (reason) {
    if (isNotConnected(reason?.message)) return false;
  }
  if (answer && !answer.ok) return false; // surely not taken: when the host is not sure, it gives no answer
  if (answer && await removeFromBrowser(item.id).catch(() => false)) {
    showTaken().catch(() => {});
    return true;
  }
  // GoDownloader may have it, but the browser keeps it.
  api.runtime.sendNativeMessage(HOST, { v: 1, type: 'drop', id: request.id }).catch(() => {});
  return false;
}

/** Rejects when the promise takes longer than until the given time. */
function before(time, promise) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('too late')), time - Date.now());
    promise.then(resolve, reject).finally(() => clearTimeout(timer));
  });
}

/** Ends a download of the browser and takes it off its list. Returns false when it is finished or was ended by the user. */
async function removeFromBrowser(id) {
  const find = async () => (await api.downloads.search({ id }))[0];
  const item = await find();
  if (!item || item.state === 'complete' || item.error === 'USER_CANCELED') return false;
  await api.downloads.cancel(id); // no error when the download has just finished
  const left = await find().catch(() => undefined);
  if (left?.state === 'complete' || left?.state === 'in_progress') return false;
  await api.downloads.erase({ id }).catch(() => {});
  return true;
}

let reset;

async function showAdded() {
  await show('✓', '#16a34a', TITLE);
  reset = setTimeout(() => void show('', '#16a34a', TITLE), 4000);
}

/** Like after a click in the menu, but a problem stays until the user has read it in the popup. */
async function showTaken() {
  if (await api.action.getBadgeText({}) !== '!') await showAdded();
}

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
