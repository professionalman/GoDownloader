import { render, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as DesktopService from './bindings/downloader/cmd/desktop/desktopservice';
import { resetBackendClient, setBackendClient } from './api';
import { DesktopBackendClient } from './transport/desktop';
import App from './App';

vi.mock('@wailsio/runtime', () => ({ Events: { On: vi.fn(() => () => {}) } }));
vi.mock('./bindings/downloader/cmd/desktop/desktopservice', async (original) => {
  const names = Object.keys(await original<typeof DesktopService>());
  return Object.fromEntries(names.map((name) => [name, vi.fn()]));
});
const service = vi.mocked(DesktopService);

beforeEach(() => {
  vi.spyOn(console, 'error').mockImplementation(() => {});
  vi.spyOn(console, 'warn').mockImplementation(() => {});
  for (const method of Object.values(service)) (method as ReturnType<typeof vi.fn>).mockResolvedValue(null);
  setBackendClient(new DesktopBackendClient());
});
afterEach(() => resetBackendClient());

// After an update, the update helper waits two minutes for this report from the page. Without it the helper takes the
// new version for broken and puts the old one back. The report must therefore not depend on the list of downloads.
describe('the page reports that it runs', () => {
  it('when the first list cannot be loaded', async () => {
    service.GetSyncSnapshot.mockRejectedValue(new Error('database busy'));
    service.GetJobs.mockRejectedValue(new Error('database busy'));
    render(<App />);
    await waitFor(() => expect(service.RecordStateSyncCompleted).toHaveBeenCalled());
  });

  it('when the list never answers', async () => {
    service.GetSyncSnapshot.mockReturnValue(new Promise(() => {}) as never);
    render(<App />);
    await waitFor(() => expect(service.RecordStateSyncCompleted).toHaveBeenCalled());
  });

  it('when there are no downloads', async () => {
    service.GetSyncSnapshot.mockResolvedValue({ cursor: 0, jobs: [], queue: { queuedDownloads: 0, items: [] } } as never);
    render(<App />);
    await waitFor(() => expect(service.RecordStateSyncCompleted).toHaveBeenCalled());
  });
});
