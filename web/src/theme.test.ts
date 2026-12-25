import { describe, expect, it } from 'vitest';

// Vitest replaces imported styles by nothing, so the file itself is read. The cast is needed without Node types.
const { readFileSync } = (await import('node:fs' as string)) as { readFileSync: (path: string, encoding: 'utf8') => string };
const css = readFileSync('src/index.css', 'utf8');
const sources = Object.values(
  import.meta.glob(['./**/*.tsx', './**/*.ts', '!./**/*.test.*', '!./bindings/**'], { query: '?raw', import: 'default', eager: true }),
) as string[];

type Rgb = [number, number, number];

/** A colour of the theme as linear RGB. */
function token(name: string): Rgb {
  const match = css.match(new RegExp(`--${name}: oklch\\(([\\d.]+) ([\\d.]+) ([\\d.]+)\\)`));
  if (!match) throw new Error(`colour ${name} is missing`);
  const [lightness, chroma, hue] = match.slice(1).map(Number);
  const a = chroma * Math.cos((hue * Math.PI) / 180);
  const b = chroma * Math.sin((hue * Math.PI) / 180);
  const l = (lightness + 0.3963377774 * a + 0.2158037573 * b) ** 3;
  const m = (lightness - 0.1055613458 * a - 0.0638541728 * b) ** 3;
  const s = (lightness - 0.0894841775 * a - 1.291485548 * b) ** 3;
  return [
    4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s,
    -1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s,
    -0.0041960863 * l - 0.7034186147 * m + 1.707614701 * s,
  ].map((channel) => Math.min(1, Math.max(0, channel))) as Rgb;
}

const encode = (v: number) => (v <= 0.0031308 ? 12.92 * v : 1.055 * v ** (1 / 2.4) - 0.055);
const decode = (v: number) => (v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4);

/** The colour of a tinted box: `share` of one colour over another, mixed the way the browser does it. */
function tint(over: Rgb, under: Rgb, share: number): Rgb {
  return over.map((v, i) => decode(encode(v) * share + encode(under[i]) * (1 - share))) as Rgb;
}

const luminance = ([r, g, b]: Rgb) => 0.2126 * r + 0.7152 * g + 0.0722 * b;

function contrast(one: Rgb, other: Rgb): number {
  const [light, dark] = [luminance(one), luminance(other)].sort((x, y) => y - x);
  return (light + 0.05) / (dark + 0.05);
}

describe('colours', () => {
  it.each([
    ['primary-text', 'primary'],
    ['destructive-text', 'destructive'],
    ['success', 'success'],
    ['warning', 'warning'],
    ['info', 'info'],
  ])('%s is readable as text on every background and on its own tint', (text, area) => {
    for (const background of ['background', 'surface', 'surface-2']) {
      expect(contrast(token(text), token(background))).toBeGreaterThanOrEqual(4.5);
      expect(contrast(token(text), tint(token(area), token(background), 0.15))).toBeGreaterThanOrEqual(4.5);
    }
  });

  it.each(['primary', 'destructive'])('white text is readable on a %s button', (area) => {
    expect(contrast(token('primary-foreground'), token(area))).toBeGreaterThanOrEqual(4.5);
  });

  it('are only used when they exist, and never as a variant for a light window', () => {
    const known = new Set([...css.matchAll(/--color-([\w-]+):/g)].map((match) => match[1]));
    const ours = /^(surface|destructive|accent|primary|secondary|muted|card|sidebar|success|warning|info|border)/;
    const unknown = new Set<string>();
    for (const source of sources) {
      expect(source).not.toMatch(/\bdark:/);
      expect(source).not.toMatch(/\b(?:text|bg|border)-(?:amber|blue|emerald|red|green|yellow|gray|zinc|slate)-\d/);
      for (const [, name] of source.matchAll(/\b(?:bg|text|border)-([a-z][a-z0-9-]*)/g)) {
        if (ours.test(name) && !known.has(name)) unknown.add(name);
      }
    }
    expect([...unknown]).toEqual([]);
  });

  it('respects the setting for less motion', () => {
    expect(css).toContain('@media (prefers-reduced-motion: reduce)');
  });
});
