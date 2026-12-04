import { describe, expect, it } from 'vitest';
import { ago, base64ToBytes, bytes, hexDump, ms, percent, tryPretty } from './format';

describe('format', () => {
  it('formats byte sizes', () => {
    expect(bytes(0)).toBe('0 B');
    expect(bytes(1023)).toBe('1023 B');
    expect(bytes(1536)).toBe('1.5 kB');
    expect(bytes(5 * 1024 * 1024)).toBe('5.0 MB');
    expect(bytes(undefined)).toBe('-');
  });
  it('formats durations', () => {
    expect(ms(12.4)).toBe('12 ms');
    expect(ms(1500)).toBe('1.50 s');
    expect(ms(45_000)).toBe('45.0 s');
    expect(ms(null)).toBe('-');
  });
  it('formats relative time against a fixed clock', () => {
    const now = Date.parse('2026-01-01T12:00:00Z');
    expect(ago('2026-01-01T11:59:30Z', now)).toMatch(/30\s?s/);
    expect(ago('2026-01-01T11:00:00Z', now)).toMatch(/1\s?h|60\s?m/);
    expect(ago(null, now)).toBe('-');
  });
  it('does not divide by zero', () => {
    expect(percent(0, 0)).not.toContain('NaN');
  });
  it('pretty-prints valid JSON and returns other text unchanged', () => {
    expect(tryPretty('{"a":1}')).toEqual({ ok: true, value: { a: 1 }, text: '{\n  "a": 1\n}' });
    expect(tryPretty('not json')).toEqual({ ok: false, text: 'not json' });
  });
  it('decodes base64 and renders a hex dump', () => {
    const data = base64ToBytes('AAECA/8=');
    expect(Array.from(data)).toEqual([0, 1, 2, 3, 255]);
    const dump = hexDump(data);
    expect(dump).toContain('00 01 02 03 ff');
  });
});
