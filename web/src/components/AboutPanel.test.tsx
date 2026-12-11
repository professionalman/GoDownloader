import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { AboutPanel } from './AboutPanel';

describe('AboutPanel', () => {
  it('shows the generated third-party notices', () => {
    render(<AboutPanel />);
    expect(screen.getByTestId('app-licence')).toHaveTextContent('Apache License, Version 2.0');
    const notices = screen.getByLabelText('Third-party software notices');
    for (const text of [
      'Third-party software notices',
      'github.com/wailsapp/wails/v3',
      'react',
      'GNU General\n  Public License version 3 or later',
      'source code is available at https://github.com/anacrolix/torrent',
      'Permission is hereby granted',
    ]) {
      expect(notices.textContent).toContain(text);
    }
  });
});
