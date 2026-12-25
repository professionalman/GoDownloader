import { describe, expect, it } from 'vitest';
import type { Job, JobStatus } from './types';
import { deduplicateJobsById, replaceJobsFromInitialLoad, reconcileJobsFromSnapshot, upsertJob, upsertJobs } from './jobState';

function makeJob(id: string, updatedAt: string, status: JobStatus = 'queued', source = `https://example.com/${id}`): Job {
  return { id, updatedAt, status, source, name: id } as Job;
}

describe('Job state reconciliation', () => {
  it('deduplicates initial data by ID and keeps the newest version in the original position', () => {
    const older = makeJob('a', '2026-08-01T08:00:00Z', 'queued');
    const other = makeJob('b', '2026-08-01T08:01:00Z', 'downloading');
    const newer = makeJob('a', '2026-08-01T08:02:00Z', 'analyzing');

    const result = deduplicateJobsById([older, other, newer]);

    expect(result.map((job) => job.id)).toEqual(['a', 'b']);
    expect(result[0]).toBe(newer);
  });

  it('preserves existing positions and removes stale in-memory duplicates during an update', () => {
    const first = makeJob('a', '2026-08-01T08:00:00Z');
    const duplicate = makeJob('a', '2026-08-01T08:01:00Z', 'downloading');
    const second = makeJob('b', '2026-08-01T08:00:00Z');
    const updatedSecond = makeJob('b', '2026-08-01T08:02:00Z', 'paused');

    const result = upsertJob([first, duplicate, second], updatedSecond);

    expect(result.map((job) => job.id)).toEqual(['a', 'b']);
    expect(result[0]).toBe(duplicate);
    expect(result[1]).toBe(updatedSecond);
  });

  it('prepends genuinely new Jobs while preserving batch response order', () => {
    const existing = makeJob('existing', '2026-08-01T08:00:00Z');
    const firstNew = makeJob('new-1', '2026-08-01T08:01:00Z');
    const secondNew = makeJob('new-2', '2026-08-01T08:02:00Z');

    expect(upsertJobs([existing], [firstNew, secondNew]).map((job) => job.id)).toEqual([
      'new-1',
      'new-2',
      'existing',
    ]);
  });

  it('does not allow an older response to overwrite a newer SSE version', () => {
    const newer = makeJob('a', '2026-08-01T08:02:00Z', 'awaiting_selection');
    const stale = makeJob('a', '2026-08-01T08:00:00Z', 'queued');

    expect(upsertJob([newer], stale)).toEqual([newer]);
  });

  it('merges an initial-load response without dropping Jobs already received over SSE', () => {
    const loadedOlder = makeJob('shared', '2026-08-01T08:00:00Z', 'queued');
    const loadedOther = makeJob('loaded', '2026-08-01T08:00:00Z');
    const liveNewer = makeJob('shared', '2026-08-01T08:03:00Z', 'downloading');
    const liveOnly = makeJob('live', '2026-08-01T08:04:00Z');

    const result = replaceJobsFromInitialLoad([liveNewer, liveOnly], [loadedOlder, loadedOlder, loadedOther]);

    expect(result.map((job) => job.id)).toEqual(['live', 'shared', 'loaded']);
    expect(result[1]).toBe(liveNewer);
  });

  it('keeps intentionally repeated sources when Job IDs differ', () => {
    const source = 'https://example.com/repeat';
    const first = makeJob('a', '2026-08-01T08:00:00Z', 'queued', source);
    const second = makeJob('b', '2026-08-01T08:01:00Z', 'queued', source);

    expect(upsertJobs([], [first, second])).toEqual([first, second]);
  });

  it('reconcileJobsFromSnapshot prunes deleted jobs while preserving newer in-memory updates', () => {
    const deletedJob = makeJob('deleted-job', '2026-08-01T08:00:00Z', 'completed');
    const liveJob = makeJob('live-job', '2026-08-01T08:05:00Z', 'downloading');
    const currentJobs = [deletedJob, liveJob];

    const snapshotLiveJob = makeJob('live-job', '2026-08-01T08:04:00Z', 'queued');
    const snapshotNewJob = makeJob('fresh-job', '2026-08-01T08:06:00Z', 'queued');
    const snapshotJobs = [snapshotLiveJob, snapshotNewJob];

    const result = reconcileJobsFromSnapshot(currentJobs, snapshotJobs);

    // deleted-job MUST be pruned (not in snapshot)
    expect(result.map((j) => j.id)).toEqual(['live-job', 'fresh-job']);
    // live-job in memory was newer (08:05 vs 08:04), so newer in-memory state is preserved
    expect(result[0].status).toBe('downloading');
    expect(result[0].updatedAt).toBe('2026-08-01T08:05:00Z');
    // fresh-job from snapshot is included
    expect(result[1].id).toBe('fresh-job');
  });

  it('keeps the newest download on top and never moves one because it changed', () => {
    const at = (id: string, createdAt: string, status: Job['status'] = 'queued') => ({ ...makeJob(id, createdAt, status), createdAt });
    const list = [at('b', '2026-08-02T00:00:00Z'), at('a', '2026-08-01T00:00:00Z')];
    const added = upsertJobs(list, [at('c', '2026-08-03T00:00:00Z'), at('between', '2026-08-01T12:00:00Z')]);
    expect(added.map((job) => job.id)).toEqual(['c', 'b', 'between', 'a']);
    const finished = upsertJobs(added, [{ ...added[2], status: 'completed', updatedAt: '2026-08-09T00:00:00Z' }]);
    expect(finished.map((job) => job.id)).toEqual(['c', 'b', 'between', 'a']);
  });
});
