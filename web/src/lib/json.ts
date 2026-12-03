export interface JsonLine {
  depth: number;
  path: string;
  /** Rendered key (object member) or undefined for array items and the root. */
  key?: string;
  kind: 'open' | 'close' | 'leaf' | 'collapsed';
  value?: unknown;
  bracket?: '{' | '[';
  count?: number;
  comma: boolean;
}

const simpleKey = /^[A-Za-z_][A-Za-z0-9_]*$/;

export function childPath(parent: string, key: string | number): string {
  if (typeof key === 'number') return `${parent}[${key}]`;
  return simpleKey.test(key) ? `${parent}.${key}` : `${parent}['${key.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}']`;
}

/** Flattens a JSON value into display lines, skipping the children of collapsed paths. */
export function flatten(root: unknown, collapsed: ReadonlySet<string>, limit = 200_000): JsonLine[] {
  const out: JsonLine[] = [];
  const walk = (value: unknown, depth: number, path: string, key: string | undefined, comma: boolean) => {
    if (out.length >= limit) return;
    if (value !== null && typeof value === 'object') {
      const isArray = Array.isArray(value);
      const entries: Array<[string | number, unknown]> = isArray ? (value as unknown[]).map((v, i) => [i, v]) : Object.entries(value as Record<string, unknown>);
      const bracket = isArray ? '[' : '{';
      if (entries.length === 0) {
        out.push({ depth, path, key, kind: 'leaf', value: isArray ? [] : {}, comma });
        return;
      }
      if (collapsed.has(path)) {
        out.push({ depth, path, key, kind: 'collapsed', bracket, count: entries.length, comma });
        return;
      }
      out.push({ depth, path, key, kind: 'open', bracket, count: entries.length, comma: false });
      entries.forEach(([k, v], i) => walk(v, depth + 1, childPath(path, k), typeof k === 'string' ? k : undefined, i < entries.length - 1));
      out.push({ depth, path, kind: 'close', bracket, comma });
      return;
    }
    out.push({ depth, path, key, kind: 'leaf', value, comma });
  };
  walk(root, 0, '$', undefined, false);
  return out;
}

/** Paths that start collapsed: deep levels and long arrays, so large documents open fast. */
export function initialCollapsed(root: unknown): Set<string> {
  const set = new Set<string>();
  let nodes = 0;
  const walk = (value: unknown, depth: number, path: string) => {
    if (value === null || typeof value !== 'object' || nodes > 50_000) return;
    nodes++;
    const isArray = Array.isArray(value);
    const size = isArray ? (value as unknown[]).length : Object.keys(value as object).length;
    if (depth >= 4 || (isArray && size > 50 && depth > 0)) {
      set.add(path);
      return;
    }
    if (isArray) (value as unknown[]).forEach((v, i) => walk(v, depth + 1, childPath(path, i)));
    else for (const [k, v] of Object.entries(value as Record<string, unknown>)) walk(v, depth + 1, childPath(path, k));
  };
  walk(root, 0, '$');
  return set;
}

/** Parses `$.a.b[0]['x y']` or `a.b[0]` into segments. Returns null when the path is malformed. */
export function parsePath(input: string): Array<string | number> | null {
  let p = input.trim();
  if (p.startsWith('$')) p = p.slice(1);
  const segs: Array<string | number> = [];
  while (p.length > 0) {
    if (p[0] === '.') {
      p = p.slice(1);
      if (p[0] === '[') continue;
      const m = /^[^.[]+/.exec(p);
      if (!m) return null;
      segs.push(m[0]);
      p = p.slice(m[0].length);
    } else if (p[0] === '[') {
      const quoted = /^\[(['"])((?:\\.|(?!\1).)*)\1\]/.exec(p);
      if (quoted) {
        segs.push(quoted[2]!.replace(/\\(.)/g, '$1'));
        p = p.slice(quoted[0].length);
        continue;
      }
      const idx = /^\[(\d+)\]/.exec(p);
      if (!idx) return null;
      segs.push(Number(idx[1]));
      p = p.slice(idx[0].length);
    } else if (segs.length === 0) {
      const m = /^[^.[]+/.exec(p);
      if (!m) return null;
      segs.push(m[0]);
      p = p.slice(m[0].length);
    } else return null;
  }
  return segs;
}

/** Resolves a path. Returns the canonical path string and the ancestors that must be expanded. */
export function resolvePath(root: unknown, input: string): { found: boolean; path: string; ancestors: string[]; value?: unknown } {
  const segs = parsePath(input);
  if (!segs) return { found: false, path: '$', ancestors: [] };
  let cur: unknown = root;
  let path = '$';
  const ancestors: string[] = ['$'];
  for (const seg of segs) {
    if (Array.isArray(cur)) {
      const i = typeof seg === 'number' ? seg : Number(seg);
      if (!Number.isInteger(i) || i < 0 || i >= cur.length) return { found: false, path, ancestors };
      cur = cur[i];
      path = childPath(path, i);
    } else if (cur !== null && typeof cur === 'object' && Object.hasOwn(cur, String(seg))) {
      cur = (cur as Record<string, unknown>)[String(seg)];
      path = childPath(path, String(seg));
    } else return { found: false, path, ancestors };
    ancestors.push(path);
  }
  return { found: true, path, ancestors, value: cur };
}

export function countMatches(lines: JsonLine[], needle: string): number {
  if (!needle) return 0;
  const n = needle.toLowerCase();
  let count = 0;
  for (const l of lines) if (lineText(l).toLowerCase().includes(n)) count++;
  return count;
}

export function lineText(l: JsonLine): string {
  const key = l.key !== undefined ? `"${l.key}": ` : '';
  if (l.kind === 'leaf') return key + JSON.stringify(l.value);
  return key;
}
