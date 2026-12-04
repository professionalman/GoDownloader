import { describe, it, expect, vi, afterEach } from 'vitest';
import { act } from '@testing-library/react';
import { mountApp } from './bootstrap';

vi.mock('./App', () => ({
  default: () => <div data-testid="stub-app">stub app</div>,
}));

afterEach(() => {
  document.body.innerHTML = '';
});

describe('mountApp', () => {
  it('throws a clear error when no container is supplied and #root is missing', () => {
    expect(() => mountApp()).toThrow('Failed to find root container element');
    expect(() => mountApp({ container: null })).toThrow('Failed to find root container element');
  });

  it('mounts into #root by default and into an explicit container when given', async () => {
    const rootEl = document.createElement('div');
    rootEl.id = 'root';
    document.body.appendChild(rootEl);
    let root = await act(async () => mountApp());
    expect(rootEl.textContent).toBe('stub app');
    act(() => root.unmount());
    expect(rootEl.textContent).toBe('');

    const custom = document.createElement('section');
    document.body.appendChild(custom);
    root = await act(async () => mountApp({ container: custom }));
    expect(custom.querySelector('[data-testid="stub-app"]')).not.toBeNull();
    expect(rootEl.textContent).toBe('');
    act(() => root.unmount());
  });
});
