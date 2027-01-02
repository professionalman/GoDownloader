import type { SettingsSection } from './settingsSections';

/** The place in the settings where the user can solve a problem, and the text of the button that leads there. */
export interface FailureAction {
  label: string;
  section: SettingsSection;
}

interface Rule extends FailureAction {
  codes?: string[];
  /** Parts of the texts of the backend. failureActions.test.ts compares them with the Go code. */
  texts: string[];
}

// The first rule that fits wins.
const RULES: readonly Rule[] = [
  {
    label: 'Install in Settings',
    section: 'dependencies',
    codes: ['YT_DLP_UNAVAILABLE'],
    texts: ['yt-dlp is unavailable. Install yt-dlp in Settings', 'yt-dlp engine not available', 'in Settings > Dependencies'],
  },
  {
    label: 'Set up qBittorrent',
    section: 'torrents',
    codes: ['QBIT_UNAVAILABLE', 'QBIT_AUTH_FAILED'],
    texts: [
      'qBittorrent is not reachable at',
      'qBittorrent did not respond at',
      'qBittorrent refused the user name or password',
      'qBittorrent engine not available',
    ],
  },
  {
    label: 'Set up sign-in',
    section: 'media-auth',
    texts: ['In Settings > Media Auth', 'media auth preparation failed'],
  },
  {
    label: 'Open download settings',
    section: 'direct',
    texts: ['Choose the built-in engine in Settings > Direct Downloads'],
  },
  {
    label: 'Open network settings',
    section: 'network',
    texts: [
      'Torrents work only with HTTP and SOCKS5 proxies',
      'The proxy asks for a user name and password',
      'The proxy did not accept the user name and password',
      'The proxy could not be reached',
      'The proxy could not reach the server',
      'or add the link again with the built-in engine',
    ],
  },
  {
    label: 'Open storage settings',
    section: 'storage',
    codes: ['INSUFFICIENT_DISK_SPACE'],
    texts: ['Not enough free space on', 'Not enough disk space is available', 'the drive is full'],
  },
];

/** Problems of a link that has expired, or of the new link that was given for one. */
export const LINK_TEXTS: readonly string[] = [
  'The server refused access to the file (403)',
  'The file was not found on the server (',
  'The server asks for a sign-in (401)',
  'The server sent a web page instead of the file',
  'The server did not accept the user name and password (',
  'The server asks for a user name and password (',
  'The server allows only encrypted connections (',
  'The server did not find the file, or it does not allow to download it (',
  'The new link leads to a different file',
  'The server of the new link does not let a download continue',
];

export const FAILURE_TEXTS: readonly string[] = RULES.flatMap((rule) => rule.texts);
export const FAILURE_CODES: readonly string[] = RULES.flatMap((rule) => rule.codes ?? []);

/** What the user can do about a problem, or null when no part of the settings helps. */
export function failureAction(text: string, code?: string): FailureAction | null {
  const rule =
    RULES.find(({ codes }) => code !== undefined && codes?.includes(code)) ??
    RULES.find(({ texts }) => texts.some((part) => text.includes(part)));
  return rule ? { label: rule.label, section: rule.section } : null;
}

/** Whether another link to the same file can help a download that stopped with this text. */
export function newLinkHelps(text: string): boolean {
  return LINK_TEXTS.some((part) => text.includes(part));
}
