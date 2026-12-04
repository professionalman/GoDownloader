import {
  Activity,
  ArrowDownToLine,
  FileArchive,
  FolderTree,
  Gauge,
  HardDrive,
  Info,
  KeyRound,
  Lock,
  Magnet,
  Network,
  Pencil,
  Plus,
  Radio,
  Settings2,
  Trash2,
  X,
} from 'lucide-react';
import { AboutPanel } from './AboutPanel';
import { useEffect, useState } from 'react';
import {
  createCategory,
  deleteCategory,
  getCategories,
  updateCategory,
  getDesktopPreferences,
  setCloseToTray,
  setAutostart,
  hasSupportBundle,
  exportSupportBundle,
  hasManagedToolSupport,
  type DesktopPreferences,
} from '../api';
import type { AppSettings, Category, FilenameConflictPolicy, UpdateSettingsPayload } from '../types';
import { cx } from '../downloadUi';
import { PowerSettingsPanel } from './PowerSettingsPanel';
import { MediaAuthPanel } from './MediaAuthPanel';
import { YtdlpToolPanel } from './YtdlpToolPanel';
import { MediaDependenciesPanel } from './MediaDependenciesPanel';

interface SettingsPanelProps {
  settings: AppSettings | null;
  onSave: (payload: UpdateSettingsPayload) => Promise<void>;
  onClose: () => void;
}

type SettingsSection = 'general' | 'storage' | 'categories' | 'media-auth' | 'network' | 'direct' | 'torrents' | 'trackers' | 'dependencies' | 'diagnostics' | 'about';

const baseSections: Array<{ id: SettingsSection; label: string; icon: typeof Settings2 }> = [
  { id: 'general', label: 'General', icon: Settings2 },
  { id: 'storage', label: 'Storage', icon: HardDrive },
  { id: 'categories', label: 'Categories', icon: FolderTree },
  { id: 'media-auth', label: 'Media Auth', icon: KeyRound },
  { id: 'network', label: 'Network', icon: Network },
  { id: 'direct', label: 'Direct Downloads', icon: ArrowDownToLine },
  { id: 'torrents', label: 'Torrents', icon: Magnet },
  { id: 'trackers', label: 'Tracker Sources', icon: Radio },
  { id: 'dependencies', label: 'Dependencies', icon: Activity },
  { id: 'about', label: 'About', icon: Info },
];

const inputClass = 'h-9 w-full rounded-md border border-border bg-surface-2 px-3 text-sm text-foreground outline-none focus:border-primary disabled:cursor-not-allowed disabled:opacity-55';

function SectionTitle({ title, description }: { title: string; description: string }) {
  return (
    <div>
      <h3 className="text-base font-semibold tracking-tight">{title}</h3>
      <p className="mt-0.5 text-xs text-muted-foreground">{description}</p>
    </div>
  );
}

function Field({ label, hint, children }: { label: string; hint?: string; children: React.ReactNode }) {
  return (
    <label className="block space-y-1.5 text-xs font-medium text-muted-foreground">
      <span>{label}</span>
      {children}
      {hint && <span className="block font-normal text-muted-foreground/80">{hint}</span>}
    </label>
  );
}

export function SettingsPanel({ settings, onSave, onClose }: SettingsPanelProps) {
  const [section, setSection] = useState<SettingsSection>('general');
  const [maxConcurrent, setMaxConcurrent] = useState(settings?.queue?.maxConcurrentDownloads || settings?.maxConcurrentDownloads || 3);
  const [downloadDir, setDownloadDir] = useState(settings?.storage?.defaultDownloadDirectory || '');
  const [tempDir, setTempDir] = useState(settings?.storage?.temporaryDirectory || '');
  const [minFreeSpaceGiB, setMinFreeSpaceGiB] = useState((settings?.storage?.minimumFreeSpaceBytes || 1073741824) / 1024 ** 3);
  const [conflictPolicy, setConflictPolicy] = useState<FilenameConflictPolicy>(settings?.storage?.defaultConflictPolicy || 'rename');
  const [categories, setCategories] = useState<Category[]>([]);
  const [catName, setCatName] = useState('');
  const [catDir, setCatDir] = useState('');
  const [editingCatId, setEditingCatId] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [success, setSuccess] = useState('');
  const [desktopPrefs, setDesktopPrefs] = useState<DesktopPreferences | null>(null);
  const [desktopLoading, setDesktopLoading] = useState(false);
  const [desktopError, setDesktopError] = useState('');

  const supportBundleSupported = hasSupportBundle();
  const effectiveSections = supportBundleSupported
    ? [...baseSections, { id: 'diagnostics' as SettingsSection, label: 'Diagnostics', icon: FileArchive }]
    : baseSections;

  const [bundleExporting, setBundleExporting] = useState(false);
  const [bundleStatus, setBundleStatus] = useState<'idle' | 'exporting' | 'saved' | 'cancelled' | 'error'>('idle');
  const [bundleFileName, setBundleFileName] = useState('');
  const [bundleError, setBundleError] = useState('');

  const handleExportSupportBundle = async () => {
    setBundleExporting(true);
    setBundleStatus('exporting');
    setBundleError('');
    try {
      const result = await exportSupportBundle();
      if (!result || result.status === 'cancelled') {
        setBundleStatus('cancelled');
      } else if (result.status === 'saved') {
        setBundleStatus('saved');
        setBundleFileName(result.fileName || '');
      } else {
        setBundleStatus('error');
        setBundleError('Failed to export diagnostic support bundle.');
      }
    } catch (err: unknown) {
      setBundleStatus('error');
      setBundleError(err instanceof Error ? err.message : 'Failed to export diagnostic support bundle.');
    } finally {
      setBundleExporting(false);
    }
  };

  useEffect(() => {
    if (!settings) return;
    setMaxConcurrent(settings.queue?.maxConcurrentDownloads || settings.maxConcurrentDownloads || 3);
    if (settings.storage) {
      setDownloadDir(settings.storage.defaultDownloadDirectory);
      setTempDir(settings.storage.temporaryDirectory);
      setMinFreeSpaceGiB(settings.storage.minimumFreeSpaceBytes / 1024 ** 3);
      setConflictPolicy(settings.storage.defaultConflictPolicy);
    }
  }, [settings]);

  const loadCategories = async () => {
    try { setCategories(await getCategories()); } catch { setCategories([]); }
  };

  useEffect(() => { void loadCategories(); }, []);

  useEffect(() => {
    const loadPrefs = async () => {
      try {
        const prefs = await getDesktopPreferences();
        setDesktopPrefs(prefs);
      } catch (err: unknown) {
        setDesktopError(err instanceof Error ? err.message : 'Failed to load desktop preferences');
      }
    };
    void loadPrefs();
  }, []);

  const handleToggleCloseToTray = async (checked: boolean) => {
    try {
      setDesktopLoading(true);
      setDesktopError('');
      const updated = await setCloseToTray(checked);
      if (updated) setDesktopPrefs(updated);
    } catch (err: unknown) {
      setDesktopError(err instanceof Error ? err.message : 'Failed to update close to tray preference');
    } finally {
      setDesktopLoading(false);
    }
  };

  const handleToggleAutostart = async (checked: boolean) => {
    try {
      setDesktopLoading(true);
      setDesktopError('');
      const updated = await setAutostart(checked);
      if (updated) setDesktopPrefs(updated);
    } catch (err: unknown) {
      setDesktopError(err instanceof Error ? err.message : 'Failed to update Windows autostart setting');
    } finally {
      setDesktopLoading(false);
    }
  };

  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !saving) {
        onClose();
      }
    };
    window.addEventListener('keydown', handleKeyDown);
    return () => window.removeEventListener('keydown', handleKeyDown);
  }, [onClose, saving]);

  // OBS-7: General and Storage edits are compared with the loaded settings, so Save/Discard appear only when
  // something actually changed (the same model as the D-5 network save bar).
  const baseline = {
    maxConcurrent: settings?.queue?.maxConcurrentDownloads || settings?.maxConcurrentDownloads || 3,
    downloadDir: settings?.storage?.defaultDownloadDirectory || '',
    tempDir: settings?.storage?.temporaryDirectory || '',
    minFreeSpaceGiB: (settings?.storage?.minimumFreeSpaceBytes || 1073741824) / 1024 ** 3,
    conflictPolicy: (settings?.storage?.defaultConflictPolicy || 'rename') as FilenameConflictPolicy,
  };
  const coreDirty =
    maxConcurrent !== baseline.maxConcurrent ||
    downloadDir !== baseline.downloadDir ||
    tempDir !== baseline.tempDir ||
    minFreeSpaceGiB !== baseline.minFreeSpaceGiB ||
    conflictPolicy !== baseline.conflictPolicy;

  const discardCoreChanges = () => {
    setMaxConcurrent(baseline.maxConcurrent);
    setDownloadDir(baseline.downloadDir);
    setTempDir(baseline.tempDir);
    setMinFreeSpaceGiB(baseline.minFreeSpaceGiB);
    setConflictPolicy(baseline.conflictPolicy);
    setError('');
    setSuccess('');
  };

  const saveCoreSettings = async () => {
    if (maxConcurrent < 1 || maxConcurrent > 20) throw new Error('Max concurrent downloads must be between 1 and 20');
    if (minFreeSpaceGiB < 0) throw new Error('Minimum free space must be non-negative');
    await onSave({
      queue: { maxConcurrentDownloads: maxConcurrent },
      storage: {
        defaultDownloadDirectory: downloadDir,
        temporaryDirectory: tempDir,
        minimumFreeSpaceBytes: Math.round(minFreeSpaceGiB * 1024 ** 3),
        defaultConflictPolicy: conflictPolicy,
      },
    });
  };

  const handleSaveSettings = async () => {
    try {
      setSaving(true);
      setError('');
      setSuccess('');
      await saveCoreSettings();
      setSuccess('Settings updated successfully.');
    } catch (reason: unknown) {
      setError(reason instanceof Error ? reason.message : 'Failed to update settings');
    } finally {
      setSaving(false);
    }
  };

  const handleSaveCategory = async () => {
    if (!catName.trim() || !catDir.trim()) {
      setError('Category name and directory are required');
      return;
    }
    try {
      setError('');
      if (editingCatId) await updateCategory(editingCatId, { name: catName.trim(), directory: catDir.trim() });
      else await createCategory({ name: catName.trim(), directory: catDir.trim() });
      setEditingCatId(null);
      setCatName('');
      setCatDir('');
      await loadCategories();
    } catch (reason: unknown) {
      setError(reason instanceof Error ? reason.message : 'Failed to save category');
    }
  };

  const handleDeleteCategory = async (id: string) => {
    if (!confirm('Delete this category? Existing jobs retain their destination folders.')) return;
    try {
      await deleteCategory(id);
      await loadCategories();
    } catch (reason: unknown) {
      setError(reason instanceof Error ? reason.message : 'Failed to delete category');
    }
  };

  const powerSection = section === 'network' || section === 'direct' || section === 'torrents' || section === 'trackers';
  // Once opened, the network panel stays mounted (hidden) while Settings is open, so its unsaved edits survive tab
  // switches instead of being silently discarded.
  const [powerMounted, setPowerMounted] = useState(false);
  const [powerDirty, setPowerDirty] = useState(false);
  useEffect(() => { if (powerSection) setPowerMounted(true); }, [powerSection]);

  return (
    <div className="fixed inset-0 z-50 grid bg-black/75 sm:place-items-center sm:p-4" onMouseDown={(event) => {
      if (event.target === event.currentTarget && !saving) onClose();
    }}>
      <section className="flex h-[100dvh] w-full flex-col overflow-hidden bg-background sm:h-[86vh] sm:max-w-5xl sm:rounded-lg sm:border sm:border-border" role="dialog" aria-modal="true" aria-labelledby="settings-title">
        <header className="flex shrink-0 items-start gap-3 border-b border-border px-4 py-3">
          <span className="grid size-9 place-items-center rounded-md border border-border bg-surface-2 text-muted-foreground"><Settings2 className="size-4" /></span>
          <div className="min-w-0 flex-1">
            <h2 id="settings-title" className="text-base font-semibold">Settings</h2>
            <p className="text-xs text-muted-foreground">Configure GoDownloader storage, network, torrent, and engine defaults.</p>
          </div>
          <button type="button" className="grid size-8 place-items-center rounded-md text-muted-foreground hover:bg-surface-2 hover:text-foreground" onClick={onClose} aria-label="Close settings"><X className="size-4" /></button>
        </header>

        <div className="flex min-h-0 flex-1 flex-col md:flex-row">
          <nav className="scrollbar-thin flex shrink-0 gap-1.5 overflow-x-auto border-b border-border bg-sidebar p-2 md:w-56 md:flex-col md:overflow-y-auto md:border-b-0 md:border-r" aria-label="Settings sections">
            {effectiveSections.map((item) => {
              const Icon = item.icon;
              return (
                <button key={item.id} type="button" onClick={() => setSection(item.id)} aria-current={section === item.id ? 'true' : undefined} className={cx('flex h-8 shrink-0 items-center gap-2 whitespace-nowrap rounded-md px-3 text-sm transition-colors', section === item.id ? 'bg-sidebar-accent text-foreground' : 'text-muted-foreground hover:bg-sidebar-accent/60 hover:text-foreground')}>
                  <Icon className="size-4 shrink-0" /> {item.label}
                </button>
              );
            })}
          </nav>

          <form onSubmit={(event) => { event.preventDefault(); void handleSaveSettings(); }} className="scrollbar-thin min-w-0 flex-1 overflow-y-auto p-4 sm:p-5">
            {section === 'general' && (
              <div className="max-w-md space-y-5">
                <SectionTitle title="General" description="Global behaviour of the download scheduler." />
                <Field label="Maximum concurrent downloads" hint="Applies across all engines. Accepted range: 1–20.">
                  <input id="max-concurrent-input" aria-label="Max Concurrent Downloads" type="number" min={1} max={20} className={inputClass} value={maxConcurrent} onChange={(event) => setMaxConcurrent(Number(event.target.value) || 1)} disabled={saving} />
                </Field>

                {desktopPrefs != null && (
                  <div className="space-y-4 pt-3 border-t border-border">
                    <div>
                      <h4 className="text-sm font-semibold tracking-tight">Desktop Integration</h4>
                      <p className="mt-0.5 text-xs text-muted-foreground">Manage window close behavior and system startup.</p>
                    </div>

                    {desktopError && (
                      <div role="alert" className="rounded-md border border-destructive/50 bg-destructive/10 p-2.5 text-xs text-destructive">
                        {desktopError}
                      </div>
                    )}

                    <div className="space-y-3">
                      <label className="flex items-start gap-3 cursor-pointer">
                        <input
                          type="checkbox"
                          id="close-to-tray-checkbox"
                          aria-label="Close to tray"
                          checked={desktopPrefs.closeToTray}
                          disabled={desktopLoading || saving}
                          onChange={(e) => void handleToggleCloseToTray(e.target.checked)}
                          className="mt-0.5 size-4 rounded border-border text-primary focus:ring-primary disabled:opacity-50"
                        />
                        <div className="space-y-0.5">
                          <span className="text-sm font-medium text-foreground">Close to tray</span>
                          <p className="text-xs text-muted-foreground">Keep GoDownloader running in the system tray when the window is closed.</p>
                        </div>
                      </label>

                      <label className="flex items-start gap-3 cursor-pointer">
                        <input
                          type="checkbox"
                          id="autostart-checkbox"
                          aria-label="Start GoDownloader with Windows"
                          checked={desktopPrefs.autostartEnabled}
                          disabled={desktopLoading || saving}
                          onChange={(e) => void handleToggleAutostart(e.target.checked)}
                          className="mt-0.5 size-4 rounded border-border text-primary focus:ring-primary disabled:opacity-50"
                        />
                        <div className="space-y-0.5">
                          <span className="text-sm font-medium text-foreground">Start GoDownloader with Windows</span>
                          <p className="text-xs text-muted-foreground">Start GoDownloader in the background when you sign in to Windows.</p>
                        </div>
                      </label>
                    </div>
                  </div>
                )}
              </div>
            )}

            {section === 'storage' && (
              <div className="max-w-xl space-y-5">
                <SectionTitle title="Storage" description="Where completed and temporary files are written on this host." />
                <Field label="Default download directory">
                  <input id="default-download-dir" className={inputClass} value={downloadDir} onChange={(event) => setDownloadDir(event.target.value)} disabled={saving || settings?.storage?.overrides?.defaultDownloadDirectory} />
                  {settings?.storage?.overrides?.defaultDownloadDirectory && <span className="inline-flex items-center gap-1 text-xs text-muted-foreground"><Lock className="size-3" /> Controlled by DOWNLOAD_DIR</span>}
                </Field>
                <Field label="Temporary working directory">
                  <input id="temp-dir" className={inputClass} value={tempDir} onChange={(event) => setTempDir(event.target.value)} disabled={saving || settings?.storage?.overrides?.temporaryDirectory} />
                </Field>
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field label="Minimum free-space reserve (GiB)"><input id="min-free-space" type="number" step="0.1" min="0" className={inputClass} value={minFreeSpaceGiB} onChange={(event) => setMinFreeSpaceGiB(Number(event.target.value) || 0)} disabled={saving || settings?.storage?.overrides?.minimumFreeSpaceBytes} /></Field>
                  <Field label="Filename conflict policy"><select id="default-conflict-policy" className={inputClass} value={conflictPolicy} onChange={(event) => setConflictPolicy(event.target.value as FilenameConflictPolicy)} disabled={saving || settings?.storage?.overrides?.defaultConflictPolicy}><option value="rename">Rename with suffix</option><option value="overwrite">Overwrite existing</option><option value="fail">Fail download</option></select></Field>
                </div>
              </div>
            )}

            {section === 'categories' && (
              <div className="space-y-4">
                <SectionTitle title="Categories" description="Map reusable category names to destination folders." />
                <ul className="space-y-2">
                  {categories.map((category) => (
                    <li key={category.id} className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-3 rounded-lg border border-border bg-surface p-3">
                      <div className="min-w-0"><p className="truncate text-sm font-medium">{category.name}</p><p className="truncate text-xs text-muted-foreground">Configured: {category.directory}</p>{category.resolvedDirectory && <p className="truncate text-xs text-muted-foreground">Resolved: {category.resolvedDirectory}</p>}</div>
                      <div className="flex gap-1.5">
                        <button type="button" className="grid size-8 place-items-center rounded-md border border-border bg-surface-2 text-muted-foreground hover:text-foreground" aria-label={`Edit ${category.name}`} onClick={() => { setEditingCatId(category.id); setCatName(category.name); setCatDir(category.directory); }}><Pencil className="size-3.5" /></button>
                        <button type="button" className="grid size-8 place-items-center rounded-md border border-destructive/40 bg-destructive/10 text-destructive hover:bg-destructive/20" aria-label={`Delete ${category.name}`} onClick={() => void handleDeleteCategory(category.id)}><Trash2 className="size-3.5" /></button>
                      </div>
                    </li>
                  ))}
                </ul>
                <div className="grid gap-2 rounded-lg border border-border bg-surface p-3 sm:grid-cols-[minmax(0,0.8fr)_minmax(0,1.2fr)_auto]">
                  <input aria-label="Category name" className={inputClass} placeholder="Category name" value={catName} onChange={(event) => setCatName(event.target.value)} />
                  <input aria-label="Category directory" className={inputClass} placeholder="Folder or absolute path" value={catDir} onChange={(event) => setCatDir(event.target.value)} />
                  <button type="button" className="inline-flex h-9 items-center justify-center gap-1.5 rounded-md bg-primary px-3 text-sm font-medium text-primary-foreground" onClick={() => void handleSaveCategory()}><Plus className="size-4" />{editingCatId ? 'Update' : 'Add'}</button>
                </div>
              </div>
            )}

            {section === 'media-auth' && <MediaAuthPanel />}

            {/* The panel's fields are initialised from settings, so it is only rendered once they are loaded; saving
                defaults over unloaded settings would overwrite the stored configuration. */}
            {powerSection && !settings && <p role="status" className="text-sm text-muted-foreground">Settings have not loaded yet, so these settings cannot be edited. Close and reopen Settings to try again.</p>}
            {settings && (powerSection || powerMounted) && <PowerSettingsPanel settings={settings} onSave={onSave} activeSection={powerSection ? section : 'none'} onDirtyChange={setPowerDirty} />}

            {section === 'about' && (
              <div className="space-y-4">
                <SectionTitle title="About" description="Open-source licences and notices." />
                <AboutPanel />
              </div>
            )}
            {section === 'dependencies' && (
              <div className="space-y-4">
                <SectionTitle title="Dependencies" description="Read-only results reported by the backend. Secrets are never displayed." />
                {hasManagedToolSupport() && <YtdlpToolPanel />}
                {hasManagedToolSupport() && <MediaDependenciesPanel />}
                {settings?.applicationResults?.length ? (
                  <ul className="grid gap-2 sm:grid-cols-2 xl:grid-cols-3">
                    {settings.applicationResults.map((result, index) => (
                      <li key={`${result.target}-${index}`} className="rounded-lg border border-border bg-surface p-3">
                        <div className="flex items-center justify-between gap-2"><p className="truncate text-sm font-medium">{result.target}</p><span className={cx('rounded-md border px-1.5 py-0.5 text-xs', result.status === 'applied' || result.status === 'ok' ? 'border-success/35 bg-success/10 text-success' : 'border-warning/35 bg-warning/10 text-warning')}>{result.status}</span></div>
                        {result.code && <p className="mt-1 text-xs text-muted-foreground">{result.code}</p>}
                        {result.message && <p className="mt-1 text-xs text-muted-foreground">{result.message}</p>}
                      </li>
                    ))}
                  </ul>
                ) : (
                  <div className="rounded-lg border border-dashed border-border bg-surface/50 px-4 py-10 text-center"><Gauge className="mx-auto size-5 text-muted-foreground" /><p className="mt-2 text-sm font-medium">No dependency application results</p><p className="mt-1 text-xs text-muted-foreground">Engine availability remains capability-driven and is reported on each job.</p></div>
                )}
              </div>
            )}

            {section === 'diagnostics' && supportBundleSupported && (
              <div className="max-w-md space-y-5">
                <SectionTitle
                  title="Diagnostic Support Bundle"
                  description="Export diagnostic information to help troubleshoot GoDownloader."
                />
                <p className="text-xs text-muted-foreground leading-relaxed">
                  Creates a diagnostic archive containing runtime and configuration facts.
                  It does not include download URLs, downloaded file names, personal paths,
                  credentials, raw database files, or application logs.
                </p>

                <div className="pt-2">
                  <button
                    type="button"
                    disabled={bundleExporting}
                    onClick={() => void handleExportSupportBundle()}
                    className="inline-flex h-9 items-center justify-center gap-2 rounded-md bg-primary px-4 text-xs font-medium text-primary-foreground shadow transition-colors hover:bg-primary/90 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:pointer-events-none disabled:opacity-50"
                  >
                    {bundleExporting ? 'Exporting…' : 'Export Support Bundle'}
                  </button>
                </div>

                <div aria-live="polite" className="text-xs space-y-1">
                  {bundleStatus === 'saved' && (
                    <p className="text-emerald-500 font-medium">
                      Diagnostic support bundle exported successfully: {bundleFileName}
                    </p>
                  )}
                  {bundleStatus === 'cancelled' && (
                    <p className="text-muted-foreground">
                      Support bundle export was cancelled.
                    </p>
                  )}
                  {bundleStatus === 'error' && (
                    <p role="alert" className="text-destructive font-medium">
                      {bundleError || 'Failed to export diagnostic support bundle.'}
                    </p>
                  )}
                </div>
              </div>
            )}
          </form>
        </div>

        {powerDirty && !(section === 'network' || section === 'direct' || section === 'torrents') && <div className="mx-4 mb-3 rounded-md border border-warning/35 bg-warning/10 px-3 py-2 text-xs text-warning" role="status">Unsaved Network, Direct Downloads or Torrents changes. Save them from one of those tabs before closing Settings; other Save buttons do not include them.</div>}
        {(error || success) && <div className={cx('mx-4 mb-3 rounded-md border px-3 py-2 text-xs', error ? 'border-destructive/40 bg-destructive/10 text-destructive' : 'border-success/35 bg-success/10 text-success')} role={error ? 'alert' : 'status'}>{error || success}</div>}
        {coreDirty && !(section === 'general' || section === 'storage') && <div className="mx-4 mb-3 rounded-md border border-warning/35 bg-warning/10 px-3 py-2 text-xs text-warning" role="status">Unsaved General or Storage changes. Save them from one of those tabs before closing Settings.</div>}
        <footer className="flex shrink-0 items-center justify-end gap-2 border-t border-border bg-background px-4 py-3">
          {coreDirty && (section === 'general' || section === 'storage') ? (
            <>
              <span className="mr-auto text-xs text-warning" role="status">Unsaved changes. They are not applied until you save.</span>
              <button type="button" className="h-9 rounded-md border border-border bg-surface-2 px-4 text-sm" onClick={discardCoreChanges} disabled={saving}>Discard changes</button>
              <button type="button" className="h-9 rounded-md bg-primary px-4 text-sm font-medium text-primary-foreground disabled:opacity-50" onClick={() => void handleSaveSettings()} disabled={saving}>{saving ? 'Saving…' : 'Save changes'}</button>
            </>
          ) : (
            <button type="button" className="h-9 rounded-md border border-border bg-surface-2 px-4 text-sm" onClick={onClose} disabled={saving}>Close</button>
          )}
        </footer>
      </section>
    </div>
  );
}
