import { describe, expect, it } from 'vitest';
import { childPath, countMatches, flatten, initialCollapsed, parsePath, resolvePath } from './json';

describe('childPath', () => {
  it('uses dot notation for simple keys and brackets for the rest', () => {
    expect(childPath('$', 'a')).toBe('$.a');
    expect(childPath('$.a', 3)).toBe('$.a[3]');
    expect(childPath('$', 'x y')).toBe("$['x y']");
    expect(childPath('$', "it's")).toBe("$['it\\'s']");
  });
});

describe('parsePath', () => {
  it('parses dots, indexes and quoted keys', () => {
    expect(parsePath('$.a.b[0]')).toEqual(['a', 'b', 0]);
    expect(parsePath('a.b[12].c')).toEqual(['a', 'b', 12, 'c']);
    expect(parsePath("$['x y'].z")).toEqual(['x y', 'z']);
    expect(parsePath('$')).toEqual([]);
  });
  it('round-trips every path that childPath produces', () => {
    for (const key of ['a', 'x y', "it's", 'a.b', 'back\\slash', '0', 'ключ']) {
      expect(parsePath(childPath('$', key))).toEqual([key]);
    }
  });
  it('rejects malformed paths', () => {
    expect(parsePath('$.a[')).toBeNull();
    expect(parsePath('$.a[x]')).toBeNull();
    expect(parsePath('$..')).toBeNull();
  });
});

describe('resolvePath', () => {
  const doc = { data: { items: [{ id: 'a' }, { id: 'b' }], 'odd key': null }, __proto__: null };
  it('finds values and reports the ancestors to expand', () => {
    const r = resolvePath(doc, '$.data.items[1].id');
    expect(r.found).toBe(true);
    expect(r.value).toBe('b');
    expect(r.ancestors).toEqual(['$', '$.data', '$.data.items', '$.data.items[1]', '$.data.items[1].id']);
  });
  it('finds null values', () => {
    expect(resolvePath(doc, "$.data['odd key']")).toMatchObject({ found: true, value: null });
  });
  it('does not follow missing keys, bad indexes or inherited properties', () => {
    expect(resolvePath(doc, '$.data.missing').found).toBe(false);
    expect(resolvePath(doc, '$.data.items[2]').found).toBe(false);
    expect(resolvePath({ a: 1 }, '$.constructor').found).toBe(false);
    expect(resolvePath({ a: 1 }, '$.toString').found).toBe(false);
  });
});

describe('flatten', () => {
  it('produces open, leaf and close lines with commas', () => {
    const lines = flatten({ a: 1, b: [true, null] }, new Set());
    expect(lines.map((l) => `${l.kind}:${l.path}`)).toEqual(['open:$', 'leaf:$.a', 'open:$.b', 'leaf:$.b[0]', 'leaf:$.b[1]', 'close:$.b', 'close:$']);
    expect(lines[1]!.comma).toBe(true);
    expect(lines[4]!.comma).toBe(false);
  });
  it('hides the children of collapsed paths', () => {
    const lines = flatten({ a: { b: { c: 1 } } }, new Set(['$.a']));
    expect(lines.map((l) => l.kind)).toEqual(['open', 'collapsed', 'close']);
    expect(lines[1]!.count).toBe(1);
  });
  it('renders empty containers as leaves and respects the line limit', () => {
    expect(flatten({ a: [], b: {} }, new Set()).filter((l) => l.kind === 'leaf')).toHaveLength(2);
    const big = Array.from({ length: 5000 }, (_, i) => i);
    expect(flatten(big, new Set(), 100).length).toBeLessThanOrEqual(102);
  });
});

describe('initialCollapsed', () => {
  it('collapses deep levels and long nested arrays', () => {
    const doc = { l1: { l2: { l3: { l4: { l5: 1 } } } }, list: Array.from({ length: 60 }, (_, i) => i) };
    const set = initialCollapsed(doc);
    expect(set.has('$.l1.l2.l3.l4')).toBe(true);
    expect(set.has('$.list')).toBe(true);
    expect(set.has('$.l1')).toBe(false);
  });
});

describe('countMatches', () => {
  it('counts lines case-insensitively in keys and values', () => {
    const lines = flatten({ Email: 'a@example.com', note: 'EMAIL sent' }, new Set());
    expect(countMatches(lines, 'email')).toBe(2);
    expect(countMatches(lines, '')).toBe(0);
  });
});
