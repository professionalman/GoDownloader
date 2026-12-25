/** The sections of the settings dialog. Other parts of the page can ask for the dialog to open at one of them. */
export type SettingsSection =
  | 'general'
  | 'storage'
  | 'categories'
  | 'media-auth'
  | 'network'
  | 'direct'
  | 'torrents'
  | 'trackers'
  | 'dependencies'
  | 'browser'
  | 'diagnostics'
  | 'about';
