// Smoke check of the real pages in a real browser: the headless program (cmd/server) serves web/dist, and Microsoft
// Edge opens it without a window.
//
//   go build -o <program> ./cmd/server
//   cd web && npm run build
//   npm run test:browser -- <program> [--screenshots <folder>]
//
// The variable SMOKE_SERVER can name the program instead. Each check prints one line. When one fails, the exit code is
// 1, and a picture of the page is in the folder, or in the temporary folder of Windows. The check needs no internet. It
// keeps away from an installed GoDownloader: the program gets its own variables, folders and key.
import { spawn, spawnSync } from 'node:child_process';
import { hash, randomBytes } from 'node:crypto';
import { once } from 'node:events';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { parseArgs, stripVTControlCharacters } from 'node:util';

const LONGEST_RUN_MS = 120_000; // and as long again for cleaning up
const PATIENCE_MS = 15_000; // for one step on the page
const NARROW_PX = 800;
const NOWHERE = 'http://127.0.0.1:1'; // nothing answers there
const FOLDER_NAME = 'godownloader-smoke-';
const PAGES = path.join(import.meta.dirname, '..', 'dist');

const { values: options, positionals } = parseArgs({
  allowPositionals: true,
  options: { screenshots: { type: 'string' } },
});
const typed = (name) => path.resolve(process.env.INIT_CWD ?? '', name); // npm itself changes to web/
const named = positionals[0] ?? process.env.SMOKE_SERVER;
if (!named) stop('Which program? npm run test:browser -- <program>');
const program = typed(named);
if (!fs.existsSync(program)) stop(`There is no ${program}. Build it: go build -o <program> ./cmd/server`);
if (!fs.existsSync(path.join(PAGES, 'index.html'))) stop(`There are no pages in ${PAGES}. Build them: npm run build`);

// Everything of a run is in this folder. The first process creates it, and the second one gets its name: see supervise.
const folder = process.env.SMOKE_FOLDER ?? fs.mkdtempSync(path.join(os.tmpdir(), FOLDER_NAME));
const downloads = path.join(folder, 'downloads');
const log = path.join(folder, 'program.log');
const key = `GoDownloader/Smoke/${path.basename(folder)}`;

function stop(why) {
  console.error(`smoke: ${why}`);
  process.exit(1);
}

/** The program reads the key of its saved passwords from the Windows Credential Manager only when it starts. */
const forgetKey = () => spawnSync('cmdkey', [`/delete:${key}`]);

const seconds = (began) => `${((performance.now() - began) / 1000).toFixed(1)} s`;

/**
 * Runs the checks in a second process, whose temporary folder Edge uses as well. However that process ends, nothing
 * stays behind: the program and Edge end together with it, and the rest is deleted here.
 */
async function supervise() {
  await deleteOldFolders();
  const checking = spawn(process.execPath, process.argv.slice(1), {
    stdio: 'inherit',
    env: { ...process.env, TEMP: folder, TMP: folder, SMOKE_FOLDER: folder },
  });
  const end = () => spawnSync('taskkill', ['/f', '/t', '/pid', checking.pid]);
  for (const signal of ['SIGINT', 'SIGBREAK', 'SIGHUP']) process.on(signal, end);
  setTimeout(() => {
    console.log(`FAIL  the checks did not finish in ${LONGEST_RUN_MS / 1000} s`);
    end();
  }, LONGEST_RUN_MS);
  const [code] = await once(checking, 'exit');

  forgetKey();
  await deleteFolder();
  console.log(`smoke: ${code === 0 ? 'ok' : 'FAILED'} after ${seconds(0)}`);
  return code === 0 ? 0 : 1;
}

/** A run that was killed itself leaves its folder. No run takes an hour, so the older ones are not in use. */
async function deleteOldFolders() {
  for (const entry of fs.readdirSync(os.tmpdir(), { withFileTypes: true })) {
    if (!entry.isDirectory() || !entry.name.startsWith(FOLDER_NAME)) continue;
    const old = path.join(os.tmpdir(), entry.name);
    if (!(fs.statSync(old, { throwIfNoEntry: false })?.mtimeMs < Date.now() - 3_600_000)) continue;
    await fs.promises.rm(old, { recursive: true, force: true }).catch(() => {});
  }
}

/** Edge keeps its files until it has really ended. On a busy PC, that can take many seconds. */
async function deleteFolder() {
  const end = Date.now() + LONGEST_RUN_MS;
  for (;;) {
    try {
      return await fs.promises.rm(folder, { recursive: true, force: true });
    } catch (error) {
      if (Date.now() > end) return console.log(`smoke: ${folder} could not be deleted: ${error.message}`);
      await sleep(100);
    }
  }
}

/** Starts a web server on a free port of this PC. */
async function listen(webServer) {
  webServer.listen(0, '127.0.0.1');
  await once(webServer, 'listening');
  return webServer.address().port;
}

/** Starts the program and waits until it serves the page. */
async function startProgram() {
  const placeholder = http.createServer();
  const address = `127.0.0.1:${await listen(placeholder)}`;
  await new Promise((closed) => placeholder.close(closed));

  const output = fs.openSync(log, 'w');
  const server = spawn(program, {
    cwd: folder,
    windowsHide: true,
    stdio: ['ignore', output, output],
    // Only these variables: nothing of an installed GoDownloader, and a PATH without yt-dlp and other programs. With a
    // proxy that does not exist, nothing reaches the internet, and Windows is not asked for one, which can take long.
    env: {
      SystemRoot: process.env.SystemRoot,
      PATH: folder,
      TEMP: folder,
      TMP: folder,
      APPDATA: folder,
      LOCALAPPDATA: folder,
      USERPROFILE: folder,
      LISTEN_ADDR: address,
      WEB_DIR: PAGES,
      DOWNLOAD_DIR: downloads,
      DATA_DIR: path.join(folder, 'data'),
      DB_PATH: path.join(folder, 'downloader.db'),
      GODOWNLOADER_KEY_TARGET: key,
      ARIA2_RPC_URL: `${NOWHERE}/jsonrpc`,
      QBIT_URL: NOWHERE,
      HTTP_PROXY: NOWHERE,
      HTTPS_PROXY: NOWHERE,
    },
  });
  await once(server, 'spawn');
  app = `http://${address}/`;
  const end = Date.now() + 2 * PATIENCE_MS;
  while (!(await fetch(app).catch(() => null))?.ok) {
    if (server.exitCode !== null || Date.now() > end) throw new Error('the program does not answer');
    await sleep(50);
  }
  forgetKey();
}

// The name is wider than the narrow window, so it also shows whether long names are cut off there.
const file = { name: `a-long-name-without-spaces-${'0123456789'.repeat(10)}.bin`, content: randomBytes(4 << 20) };
let app; // the address of the page
let page;
let checks = 0;
let failures = 0;
let part = ''; // of the page that the check looks at
const problems = []; // that the page had since the last look
const loading = new Set(); // requests of the page that are not answered yet
const alerts = new Set(); // errors that the page has shown so far

const report = (text) => problems.push(text.replace(/\s+/g, ' '));

/** The first line of an error, and what Playwright was waiting for. */
function reason(error) {
  const [first, ...rest] = stripVTControlCharacters(error.message).split('\n');
  return `${first} ${rest.find((line) => line.includes('waiting for'))?.trim() ?? ''}`.trim();
}

/**
 * Opens an empty page, whose errors all count. Nothing closes Edge, because that can take a minute: Playwright ends it
 * together with this process.
 */
async function startBrowser() {
  const { chromium } = await import('playwright'); // loads slowly, and only this process needs it
  const browser = await chromium.launch({
    channel: 'msedge',
    proxy: { server: NOWHERE, bypass: '127.0.0.1' },
    args: [
      '--disable-gpu', // the graphics card draws nothing while its driver or the screen has a problem
      '--disable-best-effort-tasks', // without its background work, Edge ends much faster on a busy PC
    ],
    handleSIGINT: false, // Ctrl+C is for supervise
    handleSIGHUP: false,
  });
  page = await browser.newPage();
  page.setDefaultTimeout(PATIENCE_MS);
  page.on('request', (request) => {
    if (request.resourceType() !== 'eventsource') loading.add(request); // the stream of events never ends
  });
  page.on('requestfinished', (request) => loading.delete(request));
  page.on('requestfailed', (request) => loading.delete(request));
  page.on('framenavigated', () => loading.clear()); // what the page before was still loading is dropped silently
  page.on('crash', () => report('the page crashed'));
  page.on('pageerror', (error) => report(`uncaught error: ${error.message}`));
  page.on('console', (message) => {
    if (message.type() !== 'error') return;
    // On the first visit, the page sometimes asks for its data before it has a session, and then repeats it.
    if (checks === 1 && message.text().includes('status of 401')) return;
    report(`error in the console: ${message.text()} (${message.location().url})`);
  });
}

/**
 * Waits until the page has loaded everything, and throws when it had a problem. An error that it shows counts as well,
 * but only once: a failed download stays in the list.
 */
async function settle() {
  const end = Date.now() + PATIENCE_MS;
  do await sleep(25);
  while (loading.size > 0 && Date.now() < end);
  for (const request of loading) report(`no answer to ${request.method()} ${request.url()}`);
  loading.clear();
  for (const text of await page.getByRole('alert').allInnerTexts()) {
    if (!alerts.has(text)) report(`the page shows an error: ${text}`);
    alerts.add(text);
  }
  if (problems.length > 0) throw new Error(problems[0]);
}

/** Runs one check and prints its line. It ends at the first problem, so that the picture shows it. */
async function check(what, steps) {
  const began = performance.now();
  checks++;
  part = '';
  await steps().catch((error) => report(reason(error)));
  await settle().catch((error) => report(reason(error)));
  const passed = problems.length === 0;
  console.log(`${passed ? 'ok  ' : 'FAIL'}  ${what} (${seconds(began)})`);
  if (passed) return true;

  failures++;
  for (const text of new Set(problems.splice(0))) console.log(`      ${part && `${part}: `}${text}`);
  const pictures = options.screenshots ? typed(options.screenshots) : path.dirname(folder);
  const picture = path.join(pictures, `godownloader-smoke-${checks}.png`);
  await page.screenshot({ path: picture, fullPage: true }).then(
    () => console.log(`      picture: ${picture}`),
    (error) => console.log(`      no picture: ${reason(error)}`),
  );
  return false;
}

async function open() {
  await page.goto(app);
  await page.getByLabel('GoDownloader Connected').waitFor();
  await settle();
}

async function show(view) {
  await page.getByRole('navigation', { name: 'navigation' }).getByRole('button', { name: view }).click();
  await settle();
}

async function openSettings() {
  await page.getByRole('button', { name: 'Settings', exact: true }).click();
  return page.getByRole('dialog', { name: 'Settings' });
}

async function checkPages(files) {
  const opened = await check('the page opens with its main parts', async () => {
    await page.goto(app);
    for (const mainPart of [
      page.getByRole('heading', { name: 'Downloads', exact: true }),
      page.getByRole('navigation', { name: 'Main navigation' }),
      page.getByRole('form', { name: 'Add downloads' }),
      page.getByRole('group', { name: 'Filter downloads' }),
      page.getByText('No downloads found'),
      page.getByLabel('GoDownloader Connected'),
    ]) {
      await mainPart.waitFor();
    }
    await show('Queue');
    await page.getByRole('region', { name: 'Queue summary' }).waitFor();
  });
  if (!opened) return; // the other checks would only wait for the same parts

  await check('a download that is started on the page is saved completely', async () => {
    await open();
    await page.getByLabel('Download source').fill(`${files}/${file.name}`);
    await page.getByRole('button', { name: 'Start', exact: true }).click();
    const card = page.getByRole('listitem').filter({ hasText: file.name });
    const state = await card.getByText(/^(Completed|Failed)$/).innerText();
    if (state !== 'Completed') throw new Error('the download failed');
    const saved = fs.readFileSync(path.join(downloads, file.name));
    if (!saved.equals(file.content)) throw new Error('the file on the disk differs from the one on the server');

    await card.getByRole('button', { name: 'Show details' }).click();
    await card.getByLabel('Compare with the checksum from the website').fill(hash('sha256', file.content));
    await card.getByRole('button', { name: 'Compare' }).click();
    await card.getByText('It arrived unchanged.').waitFor();
  });

  await check('every section of the settings opens', async () => {
    await open();
    const settings = await openSettings();
    await settings.waitFor();
    const sections = await settings.getByRole('navigation').getByRole('button').all();
    const titles = new Set();
    for (const section of sections) {
      part = await section.innerText();
      await section.click();
      await settle();
      titles.add(await settings.locator('form').getByRole('heading').first().innerText());
    }
    part = '';
    if (sections.length === 0 || titles.size < sections.length) {
      throw new Error(`${sections.length} sections, but only these titles: ${[...titles].join(', ')}`);
    }
  });

  await check('a changed setting is still there after Save and a reload', async () => {
    await open();
    await openSettings();
    const setting = page.getByLabel('Max Concurrent Downloads');
    await setting.fill('7');
    await page.getByRole('button', { name: 'Save changes' }).click();
    await page.getByText('Settings updated successfully.').waitFor();
    await open();
    await openSettings();
    const kept = await setting.inputValue();
    if (kept !== '7') throw new Error(`"Max Concurrent Downloads" was set to 7 and is now ${kept}`);
  });

  await check(`nothing is wider than a window of ${NARROW_PX} px`, async () => {
    await page.setViewportSize({ width: NARROW_PX, height: 700 });
    await open();
    for (const view of ['Downloads', 'Queue']) {
      part = view;
      await show(view);
      // The page has no scroll bar for this: what is too wide would be cut off (overflow-x in index.css).
      const tooWide = await page.evaluate(() => {
        const { scrollWidth, clientWidth } = document.documentElement;
        if (scrollWidth <= clientWidth) return '';
        const all = [...document.querySelectorAll('body *')];
        const widest = all.findLast((element) => Math.ceil(element.getBoundingClientRect().right) >= scrollWidth);
        return `${scrollWidth} px are needed for ${widest?.outerHTML.slice(0, 200)}`;
      });
      if (tooWide) throw new Error(tooWide);
    }
  });
}

/** What the second process does. */
async function runChecks() {
  const files = http.createServer((_, answer) => answer.end(file.content));
  try {
    const [port] = await Promise.all([listen(files), startProgram(), startBrowser()]);
    await checkPages(`http://127.0.0.1:${port}`);
  } catch (error) {
    failures++;
    console.log(`FAIL  ${reason(error)}`);
  }
  if (failures === 0) return 0;
  const lines = fs.existsSync(log) ? fs.readFileSync(log, 'utf8').trim().split('\n').slice(-10) : [];
  console.log(['The last lines of the program:', ...lines].join('\n      '));
  return 1;
}

process.exit(process.env.SMOKE_FOLDER ? await runChecks() : await supervise());
