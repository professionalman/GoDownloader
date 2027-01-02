import {
  Activity,
  ArrowDownToLine,
  FileArchive,
  FolderTree,
  Globe,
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
import { BrowserPanel } from './BrowserPanel';
import { useCallback, useEffect, useRef, useState } from 'react';
import {
  createCategory,
  deleteCategory,
  getCategories,
  updateCategory,
  getDesktopPreferences,
  setCloseToTray,
  setAutostart,
  setKeepAwake,
  setNotifications,
  hasSupportBundle,
  exportSupportBundle,
  hasManagedToolSupport,
  hasBrowserConnections,
  type DesktopPreferences,
} from '../api';
import type { AppSettings, Category, DownloadHours, FilenameConflictPolicy, UpdateSettingsPayload } from '../types';
import { cx } from '../downloadUi';
import { useDialogFocus } from '../hooks/useDialogFocus';
import { ConfirmDialog } from './ConfirmDialog';
import { DownloadTimes } from './DownloadTimes';
import { FolderInput } from './FolderInput';
import { SettingSwitch } from './SettingSwitch';
import { PowerSettingsPanel } from './PowerSettingsPanel';
import { MediaAuthPanel } from './MediaAuthPanel';
import { YtdlpToolPanel } from './YtdlpToolPanel';
import { MediaDependenciesPanel } from './MediaDependenciesPanel';
import type { SettingsSection } from '../settingsSections';

interface SettingsPanelProps {
  settings: AppSettings | null;
  onSave: (payload: UpdateSettingsPayload) => Promise<void>;
  onClose: () => void;
  initialSection?: SettingsSection;
  /** Called after a category was added, changed or removed. */
  onCategoriesChanged?: () => void;
}

/** The settings that General and Storage save together. */
interface CoreSettings {
  maxConcurrent: number;
  downloadHours: DownloadHours;
  downloadDir: string;
  tempDir: string;
  minFreeSpaceGiB: number;
  conflictPolicy: FilenameConflictPolicy;
}

const CORE_FIELDS = ['maxConcurrent', 'downloadHours', 'downloadDir', 'tempDir', 'minFreeSpaceGiB', 'conflictPolicy'] as const;

/** At night, when it is switched on for the first time. */
const DEFAULT_HOURS: DownloadHours = { enabled: false, from: '23:00', to: '07:00', days: [0, 1, 2, 3, 4, 5, 6] };

function coreSettings(settings: AppSettings | null): CoreSettings {
  const { enabled, from, to, days } = settings?.downloadHours ?? DEFAULT_HOURS;
  return {
    maxConcurrent: settings?.queue?.maxConcurrentDownloads || settings?.maxConcurrentDownloads || 3,
    downloadHours: { enabled, from, to, days: [...days].sort() },
    downloadDir: settings?.storage?.defaultDownloadDirectory || '',
    tempDir: settings?.storage?.temporaryDirectory || '',
    minFreeSpaceGiB: (settings?.storage?.minimumFreeSpaceBytes ?? 1024 ** 3) / 1024 ** 3,
    conflictPolicy: settings?.storage?.defaultConflictPolicy || 'rename',
  };
}

function changedFields(current: CoreSettings, before: CoreSettings) {
  return CORE_FIELDS.filter((field) => JSON.stringify(current[field]) !== JSON.stringify(before[field]));
}

function takeOverUnedited(current: CoreSettings, before: CoreSettings, next: CoreSettings): CoreSettings {
  const edited = changedFields(current, before);
  return { ...next, ...Object.fromEntries(edited.map((field) => [field, current[field]])) };
}

/** Why the download times cannot be saved, or '' when they can. */
function hoursProblem({ enabled, from, to, days }: DownloadHours): string {
  if (!enabled) return '';
  if (!from || !to) return 'Enter both times.';
  return days.length === 0 ? 'Choose at least one day.' : '';
}

/** Windows hides this folder, so files that are saved there are hard to find again. */
const HIDDEN_DATA_FOLDER = /\\AppData\\Roaming\\GoDownloader(\\|$)/i;

const RESULT_LABELS: Record<string, string> = {
  ok: 'Applied',
  applied: 'Applied',
  persisted: 'Saved',
  pending: 'Waiting',
  unavailable: 'Not available',
  unsupported: 'Not supported',
  future_jobs_only: 'New downloads only',
  ignored: 'Not used',
};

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
  { id: 'browser', label: 'Browser', icon: Globe },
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

function NotLoaded() {
  return <p role="status" className="text-sm text-muted-foreground">Settings have not loaded yet, so these settings cannot be edited. Close and reopen Settings to try again.</p>;
}

export function SettingsPanel({ settings, onSave, onClose, initialSection = 'general', onCategoriesChanged }: SettingsPanelProps) {
  const supportBundleSupported = hasSupportBundle();
  const availableSections = baseSections.filter((item) => item.id !== 'browser' || hasBrowserConnections());
  const effectiveSections = supportBundleSupported
    ? [...availableSections, { id: 'diagnostics' as SettingsSection, label: 'Diagnostics', icon: FileArchive }]
    : availableSections;
  const [section, setSection] = useState<SettingsSection>(() =>
    effectiveSections.some((item) => item.id === initialSection) ? initialSection : 'general',
  );
  const [core, setCore] = useState(() => coreSettings(settings));
  const changeCore = (change: Partial<CoreSettings>) => setCore((current) => ({ ...current, ...change }));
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

  // New settings also arrive after another group was saved. Fields that were edited here keep their edit.
  const savedCoreRef = useRef(coreSettings(settings));
  useEffect(() => {
    const before = savedCoreRef.current;
    const next = coreSettings(settings);
    savedCoreRef.current = next;
    setCore((current) => takeOverUnedited(current, before, next));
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

  /** The switches of the desktop version are saved at once. */
  const changeDesktopPrefs = async (change: () => Promise<DesktopPreferences | null>, fallback: string) => {
    try {
      setDesktopLoading(true);
      setDesktopError('');
      const updated = await change();
      if (updated) setDesktopPrefs(updated);
    } catch (err: unknown) {
      setDesktopError(err instanceof Error ? err.message : fallback);
    } finally {
      setDesktopLoading(false);
    }
  };

  // Save and Discard appear only when something actually changed.
  const baseline = coreSettings(settings);
  const changedCore = changedFields(core, baseline);
  const coreDirty = changedCore.length > 0;

  const discardCoreChanges = () => {
    setCore(baseline);
    setError('');
    setSuccess('');
  };

  const saveCoreSettings = async () => {
    if (core.maxConcurrent < 1 || core.maxConcurrent > 20) throw new Error('Max concurrent downloads must be between 1 and 20');
    if (core.minFreeSpaceGiB < 0) throw new Error('Minimum free space must be non-negative');
    const problem = hoursProblem(core.downloadHours);
    if (problem) {
      setSection('general'); // Save in Storage also saves the download times
      throw new Error(problem);
    }
    // What comes back may be written differently, for example a tidied folder path. It then replaces what was typed.
    const before = savedCoreRef.current;
    savedCoreRef.current = core;
    try {
      await onSave({
        queue: { maxConcurrentDownloads: core.maxConcurrent },
        ...(changedCore.includes('downloadHours') && { downloadHours: core.downloadHours }),
        storage: {
          defaultDownloadDirectory: core.downloadDir,
          temporaryDirectory: core.tempDir,
          minimumFreeSpaceBytes: Math.round(core.minFreeSpaceGiB * 1024 ** 3),
          defaultConflictPolicy: core.conflictPolicy,
        },
      });
    } catch (reason: unknown) {
      savedCoreRef.current = before;
      throw reason;
    }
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

  const resetCategoryFields = () => {
    setEditingCatId(null);
    setCatName('');
    setCatDir('');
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
      resetCategoryFields();
      onCategoriesChanged?.();
      await loadCategories();
    } catch (reason: unknown) {
      setError(reason instanceof Error ? reason.message : 'Failed to save category');
    }
  };

  const handleDeleteCategory = async (id: string) => {
    if (!confirm('Delete this category? Existing jobs retain their destination folders.')) return;
    try {
      await deleteCategory(id);
      if (editingCatId === id) resetCategoryFields();
      onCategoriesChanged?.();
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
  const [trackersDirty, setTrackersDirty] = useState(false);
  useEffect(() => { if (powerSection) setPowerMounted(true); }, [powerSection]);
  const [mediaAuthMounted, setMediaAuthMounted] = useState(section === 'media-auth');
  const [mediaAuthDirty, setMediaAuthDirty] = useState(false);
  useEffect(() => { if (section === 'media-auth') setMediaAuthMounted(true); }, [section]);

  const editedCategory = categories.find((category) => category.id === editingCatId);
  const categoryDirty = catName !== (editedCategory?.name ?? '') || catDir !== (editedCategory?.directory ?? '');
  const anyDirty = coreDirty || powerDirty || trackersDirty || mediaAuthDirty || categoryDirty;

  const [askBeforeClosing, setAskBeforeClosing] = useState(false);
  const requestClose = () => {
    if (saving) return;
    if (anyDirty) setAskBeforeClosing(true);
    else onClose();
  };
  const dialog = useDialogFocus<HTMLElement>(requestClose);
  const keepEditing = useCallback(() => setAskBeforeClosing(false), []);

  return (
    <div className="fixed inset-0 z-50 grid bg-black/75 sm:place-items-center sm:p-4" onMouseDown={(event) => {
      if (event.target === event.currentTarget) requestClose();
    }}>
      <section ref={dialog} tabIndex={-1} className="flex h-[100dvh] w-full flex-col overflow-hidden bg-background outline-none sm:h-[86vh] sm:max-w-5xl sm:rounded-lg sm:border sm:border-border" role="dialog" aria-modal="true" aria-labelledby="settings-title">
        <header className="flex shrink-0 items-start gap-3 border-b border-border px-4 py-3">
          <span className="grid size-9 place-items-center rounded-md border border-border bg-surface-2 text-muted-foreground"><Settings2 className="size-4" /></span>
          <div className="min-w-0 flex-1">
            <h2 id="settings-title" className="text-base font-semibold">Settings</h2>
            <p className="text-xs text-muted-foreground">Configure GoDownloader storage, network, torrent, and engine defaults.</p>
          </div>
          <button type="button" className="grid size-8 place-items-center rounded-md text-muted-foreground hover:bg-surface-2 hover:text-foreground" onClick={requestClose} disabled={saving} aria-label="Close settings"><X className="size-4" /></button>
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
                {settings ? (
                  <>
                    <Field label="Maximum concurrent downloads" hint="Applies across all engines. Accepted range: 1–20.">
                      <input id="max-concurrent-input" aria-label="Max Concurrent Downloads" type="number" min={1} max={20} className={inputClass} value={core.maxConcurrent} onChange={(event) => changeCore({ maxConcurrent: Number(event.target.value) || 1 })} disabled={saving} />
                    </Field>
                    <DownloadTimes hours={core.downloadHours} savedHours={baseline.downloadHours} onChange={(downloadHours) => changeCore({ downloadHours })} disabled={saving} />
                  </>
                ) : <NotLoaded />}

                {desktopPrefs != null && (
                  <div className="space-y-4 pt-3 border-t border-border">
                    <div>
                      <h4 className="text-sm font-semibold tracking-tight">Desktop Integration</h4>
                      <p className="mt-0.5 text-xs text-muted-foreground">Manage window close behavior, system startup, sleep and notifications.</p>
                    </div>

                    {desktopError && (
                      <div role="alert" className="rounded-md border border-destructive/50 bg-destructive/10 p-2.5 text-xs text-destructive">
                        {desktopError}
                      </div>
                    )}

                    <div className="space-y-3">
                      <SettingSwitch
                        label="Close to tray"
                        hint="Keep GoDownloader running in the system tray when the window is closed."
                        checked={desktopPrefs.closeToTray}
                        disabled={desktopLoading || saving}
                        onChange={(on) => void changeDesktopPrefs(() => setCloseToTray(on), 'Failed to update close to tray preference')}
                      />
                      <SettingSwitch
                        label="Start GoDownloader with Windows"
                        hint="Start GoDownloader in the background when you sign in to Windows."
                        checked={desktopPrefs.autostartEnabled}
                        disabled={desktopLoading || saving}
                        onChange={(on) => void changeDesktopPrefs(() => setAutostart(on), 'Failed to update Windows autostart setting')}
                      />
                      <SettingSwitch
                        label="Keep the PC awake while something is downloaded"
                        hint="Only while it is plugged in. The screen may still turn off. When everything is finished, Windows puts the PC to sleep as usual."
                        checked={desktopPrefs.keepAwake}
                        disabled={desktopLoading || saving}
                        onChange={(on) => void changeDesktopPrefs(() => setKeepAwake(on), 'Failed to update the setting that keeps the PC awake')}
                      />
                      <SettingSwitch
                        label="Show a notification when a download ends"
                        hint="Windows tells you when a download is finished or has stopped, unless you are looking at GoDownloader."
                        checked={desktopPrefs.notifications}
                        disabled={desktopLoading || saving}
                        onChange={(on) => void changeDesktopPrefs(() => setNotifications(on), 'Failed to update the notification setting')}
                      />
                    </div>
                  </div>
                )}
              </div>
            )}

            {section === 'storage' && !settings && <NotLoaded />}
            {section === 'storage' && settings && (
              <div className="max-w-xl space-y-5">
                <SectionTitle title="Storage" description="Where completed and temporary files are written on this host." />
                <div className="space-y-1.5 text-xs text-muted-foreground">
                  <label htmlFor="default-download-dir" className="block font-medium">Default download directory</label>
                  <FolderInput id="default-download-dir" label="Default download directory" className={inputClass} value={core.downloadDir} onChange={(downloadDir) => changeCore({ downloadDir })} disabled={saving || settings.storage?.overrides?.defaultDownloadDirectory} />
                  {settings.storage?.overrides?.defaultDownloadDirectory
                    ? <span className="inline-flex items-center gap-1"><Lock className="size-3" /> Controlled by DOWNLOAD_DIR</span>
                    : HIDDEN_DATA_FOLDER.test(core.downloadDir) && <p className="text-warning">This folder is hidden by Windows. Choose another folder to find your files easily. Files already downloaded stay where they are.</p>}
                </div>
                <div className="space-y-1.5 text-xs text-muted-foreground">
                  <label htmlFor="temp-dir" className="block font-medium">Temporary working directory</label>
                  <FolderInput id="temp-dir" label="Temporary working directory" className={inputClass} value={core.tempDir} onChange={(tempDir) => changeCore({ tempDir })} disabled={saving || settings.storage?.overrides?.temporaryDirectory} />
                </div>
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field label="Minimum free-space reserve (GiB)"><input id="min-free-space" type="number" step="0.1" min="0" className={inputClass} value={core.minFreeSpaceGiB} onChange={(event) => changeCore({ minFreeSpaceGiB: Number(event.target.value) || 0 })} disabled={saving || settings?.storage?.overrides?.minimumFreeSpaceBytes} /></Field>
                  <Field label="Filename conflict policy"><select id="default-conflict-policy" className={inputClass} value={core.conflictPolicy} onChange={(event) => changeCore({ conflictPolicy: event.target.value as FilenameConflictPolicy })} disabled={saving || settings?.storage?.overrides?.defaultConflictPolicy}><option value="rename">Rename with suffix</option><option value="overwrite">Overwrite existing</option><option value="fail">Fail download</option></select></Field>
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
                        <button type="button" className="grid size-8 place-items-center rounded-md border border-border bg-surface-2 text-muted-foreground hover:text-foreground disabled:opacity-35" aria-label={`Edit ${category.name}`} disabled={categoryDirty} title={categoryDirty ? 'Save or cancel your changes below first.' : undefined} onClick={() => { setEditingCatId(category.id); setCatName(category.name); setCatDir(category.directory); }}><Pencil className="size-3.5" /></button>
                        <button type="button" className="grid size-8 place-items-center rounded-md border border-destructive/40 bg-destructive/10 text-destructive hover:bg-destructive/20" aria-label={`Delete ${category.name}`} onClick={() => void handleDeleteCategory(category.id)}><Trash2 className="size-3.5" /></button>
                      </div>
                    </li>
                  ))}
                </ul>
                <div className="grid gap-2 rounded-lg border border-border bg-surface p-3 sm:grid-cols-[minmax(0,0.8fr)_minmax(0,1.2fr)_auto]">
                  <input aria-label="Category name" className={inputClass} placeholder="Category name" value={catName} onChange={(event) => setCatName(event.target.value)} />
                  <FolderInput label="Category directory" className={inputClass} placeholder="Folder or absolute path" value={catDir} onChange={setCatDir} />
                  <div className="flex justify-end gap-2">
                    {(editingCatId || categoryDirty) && <button type="button" className="h-9 rounded-md border border-border bg-surface-2 px-3 text-sm" onClick={resetCategoryFields}>Cancel</button>}
                    <button type="button" className="inline-flex h-9 items-center justify-center gap-1.5 rounded-md bg-primary px-3 text-sm font-medium text-primary-foreground" onClick={() => void handleSaveCategory()}><Plus className="size-4" />{editingCatId ? 'Update' : 'Add'}</button>
                  </div>
                </div>
              </div>
            )}

            {(section === 'media-auth' || mediaAuthMounted) && <div hidden={section !== 'media-auth'}><MediaAuthPanel onDirtyChange={setMediaAuthDirty} /></div>}

            {/* The panel's fields are initialised from settings, so it is only rendered once they are loaded; saving
                defaults over unloaded settings would overwrite the stored configuration. */}
            {powerSection && !settings && <NotLoaded />}
            {settings && (powerSection || powerMounted) && <PowerSettingsPanel settings={settings} onSave={onSave} activeSection={powerSection ? section : 'none'} onDirtyChange={setPowerDirty} onTrackersDirtyChange={setTrackersDirty} />}

            {section === 'about' && (
              <div className="space-y-4">
                <SectionTitle title="About" description="Open-source licences and notices." />
                <AboutPanel />
              </div>
            )}
            {section === 'browser' && (
              <div className="space-y-4">
                <SectionTitle title="Browser" description="GoDownloader can take over the downloads of your browser, and download links, pictures and videos with a right-click. Choose the browsers that may pass them on." />
                <BrowserPanel />
              </div>
            )}
            {section === 'dependencies' && (
              <div className="space-y-4">
                <SectionTitle title="Dependencies" description="The programs GoDownloader uses for videos, and which settings they have taken over." />
                {hasManagedToolSupport() && <YtdlpToolPanel />}
                {hasManagedToolSupport() && <MediaDependenciesPanel />}
                {(settings?.applicationResults?.length ?? 0) > 0 && (
                  <ul className="grid gap-2 sm:grid-cols-2 xl:grid-cols-3">
                    {settings?.applicationResults?.map((result, index) => (
                      <li key={`${result.target}-${index}`} className="rounded-lg border border-border bg-surface p-3">
                        <div className="flex items-center justify-between gap-2"><p className="truncate text-sm font-medium">{result.target}</p><span className={cx('shrink-0 rounded-md border px-1.5 py-0.5 text-xs', ['applied', 'ok', 'persisted'].includes(result.status) ? 'border-success/35 bg-success/10 text-success' : 'border-warning/35 bg-warning/10 text-warning')}>{RESULT_LABELS[result.status] ?? result.status.replaceAll('_', ' ')}</span></div>
                        {result.message && <p className="mt-1 text-xs text-muted-foreground">{result.message}</p>}
                      </li>
                    ))}
                  </ul>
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
                    <p className="text-success font-medium">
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
            <button type="button" className="h-9 rounded-md border border-border bg-surface-2 px-4 text-sm" onClick={requestClose} disabled={saving}>Close</button>
          )}
        </footer>
      </section>
      {askBeforeClosing && (
        <ConfirmDialog
          title="You have unsaved changes."
          closeLabel="Keep editing"
          actions={[{ label: 'Discard and close', danger: true, onClick: onClose }]}
          onClose={keepEditing}
        />
      )}
    </div>
  );
}
