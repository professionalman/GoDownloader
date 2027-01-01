import { useState } from 'react';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppSettings, DownloadHours, UpdateSettingsPayload } from '../types';
import * as api from '../api';
import { SettingsPanel } from './SettingsPanel';

vi.mock('../api', async (original) => ({
  ...(await original<typeof api>()),
  getCategories: vi.fn(),
  getDesktopPreferences: vi.fn(),
}));

const SWITCH = 'Download only at certain times';
const DAYS = ['Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday', 'Sunday'];

const off: DownloadHours = { enabled: false, from: '23:00', to: '07:00', days: [0, 1, 2, 3, 4, 5, 6] };
const weekdays: DownloadHours = { enabled: true, from: '09:00', to: '17:30', days: [1, 2, 3, 4, 5] };

const save = vi.fn<(payload: UpdateSettingsPayload) => Promise<void>>();

/** Like the page: what was saved comes back as completely new settings. */
function Page({ hours }: { hours?: DownloadHours }) {
  const [settings, setSettings] = useState({
    queue: { maxConcurrentDownloads: 3 },
    downloadHours: hours,
    storage: {
      defaultDownloadDirectory: 'C:\\Downloads',
      temporaryDirectory: 'C:\\Temp',
      minimumFreeSpaceBytes: 1024 ** 3,
      defaultConflictPolicy: 'rename',
    },
  } as AppSettings);
  return (
    <SettingsPanel
      settings={settings}
      onSave={async (payload) => {
        await save(payload);
        setSettings((current) => structuredClone({ ...current, ...payload }) as AppSettings);
      }}
      onClose={() => {}}
    />
  );
}

function open(hours?: DownloadHours) {
  render(<Page hours={hours} />);
}

const click = (name: string) => act(async () => void fireEvent.click(screen.getByRole('button', { name })));
const toggle = () => fireEvent.click(screen.getByRole('checkbox', { name: SWITCH }));
const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const saveButton = () => screen.queryByRole('button', { name: 'Save changes' });
const chosenDays = () =>
  within(screen.getByRole('group', { name: 'Begins on' }))
    .getAllByRole('button', { pressed: true })
    .map((button) => button.getAttribute('aria-label'));

beforeEach(() => {
  vi.clearAllMocks();
  save.mockReset().mockResolvedValue(undefined);
  vi.mocked(api.getCategories).mockResolvedValue([]);
  vi.mocked(api.getDesktopPreferences).mockResolvedValue(null);
});

describe('download times', () => {
  it('appear only when they are switched on, and are saved together', async () => {
    open(off);
    expect(screen.getByRole('checkbox', { name: SWITCH })).toHaveAccessibleDescription(
      'Outside of these times, downloads wait, and running ones stop and continue the next time. Start now lets a single download ignore them.',
    );
    expect(screen.queryByLabelText('From')).toBeNull();

    toggle();
    expect(screen.getByLabelText('From')).toHaveValue('23:00');
    expect(screen.getByLabelText('To')).toHaveValue('07:00');
    const days = within(screen.getByRole('group', { name: 'Begins on' })).getAllByRole('button');
    expect(days.map((day) => day.getAttribute('aria-label'))).toEqual(DAYS);
    expect(chosenDays()).toEqual(DAYS);

    type('From', '22:15');
    type('To', '06:45');
    await click('Saturday');
    await click('Sunday');
    await click('Sunday');
    await click('Save changes');
    expect(save).toHaveBeenCalledExactlyOnceWith(
      expect.objectContaining({ downloadHours: { enabled: true, from: '22:15', to: '06:45', days: [0, 1, 2, 3, 4, 5] } }),
    );
    expect(screen.getByText('Settings updated successfully.')).toBeInTheDocument();
    expect(saveButton()).toBeNull();
    expect(chosenDays()).toEqual(DAYS.filter((day) => day !== 'Saturday'));
  });

  it('are only sent when they were changed', async () => {
    open({ ...weekdays, days: [5, 4, 3, 2, 1] });
    await click('Monday');
    expect(saveButton()).not.toBeNull();
    await click('Monday');
    expect(saveButton()).toBeNull(); // as before

    type('Max Concurrent Downloads', '5');
    await click('Save changes');
    expect(save).toHaveBeenCalledTimes(1);
    expect(save.mock.calls[0][0]).toMatchObject({ queue: { maxConcurrentDownloads: 5 } });
    expect(save.mock.calls[0][0]).not.toHaveProperty('downloadHours');
  });

  it('can be used with settings that do not have them yet', async () => {
    open();
    expect(screen.getByRole('checkbox', { name: SWITCH })).not.toBeChecked();
    toggle();
    await click('Save changes');
    expect(save.mock.calls[0][0].downloadHours).toEqual({ ...off, enabled: true });
  });

  it('need at least one day', async () => {
    open(weekdays);
    for (const day of DAYS.slice(0, 5)) await click(day);
    // Storage has the same Save button.
    await click('Storage');
    await click('Save changes');
    expect(screen.getByRole('alert')).toHaveTextContent('Choose at least one day.');
    expect(save).not.toHaveBeenCalled();

    await click('Wednesday'); // General is shown again
    await click('Save changes');
    expect(screen.queryByRole('alert')).toBeNull();
    expect(save.mock.calls[0][0].downloadHours).toEqual({ ...weekdays, days: [3] });
  });

  it('need both times', async () => {
    open(weekdays);
    type('To', '');
    await click('Save changes');
    expect(screen.getByRole('alert')).toHaveTextContent('Enter both times.');
    expect(save).not.toHaveBeenCalled();
  });

  it('say when they end on the next day', () => {
    open(weekdays);
    const hint = 'Ends on the next day.';
    expect(screen.queryByText(hint)).toBeNull();
    type('To', '09:00');
    expect(screen.getByLabelText('To')).toHaveAccessibleDescription(hint);
    type('To', '00:30');
    expect(screen.getByText(hint)).toBeInTheDocument();
    type('To', '');
    expect(screen.queryByText(hint)).toBeNull();
  });

  it('keep the edit after a failed save', async () => {
    save.mockRejectedValueOnce(new Error('GoDownloader did not answer.'));
    open(weekdays);
    type('From', '10:00');
    await click('Friday');
    await click('Save changes');
    expect(screen.getByRole('alert')).toHaveTextContent('GoDownloader did not answer.');
    expect(screen.getByLabelText('From')).toHaveValue('10:00');
    expect(chosenDays()).toEqual(DAYS.slice(0, 4));

    await click('Save changes');
    expect(save.mock.calls[1][0].downloadHours).toEqual({ ...weekdays, from: '10:00', days: [1, 2, 3, 4] });
    expect(saveButton()).toBeNull();
  });

  it('keep what was saved when they are switched off', async () => {
    open(weekdays);
    type('From', '');
    for (const day of DAYS.slice(0, 5)) await click(day);
    toggle();
    expect(screen.queryByLabelText('From')).toBeNull();
    await click('Save changes');
    expect(save.mock.calls[0][0].downloadHours).toEqual({ ...weekdays, enabled: false });
  });

  it('can be discarded', async () => {
    open(weekdays);
    type('From', '10:00');
    await click('Discard changes');
    expect(screen.getByLabelText('From')).toHaveValue('09:00');
    expect(saveButton()).toBeNull();
  });
});
