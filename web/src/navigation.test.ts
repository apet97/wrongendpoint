import { describe, expect, it } from 'vitest';
import { destinations, pageCommands, resolveDestination, sections, type Destination } from './navigation';
import { matchPath, safeNext } from './router';

const owner = { role: 'owner' } as const;
const viewer = { role: 'viewer' } as const;
const sources = import.meta.glob<string>(['./pages/**/*.tsx', './components/**/*.tsx'], { eager: true, query: '?raw', import: 'default' });

const manifests = import.meta.glob<string>('./pages/**/*.navigation.ts', { eager: true, query: '?raw', import: 'default' });

// Public/account routes are mounted outside the workspace shell. Alerts and
// EndpointSettings are child panels mounted by their parent pages.
const outsideShellRouter = new Set(['Landing', 'Auth', 'MFA', 'PasswordReset', 'Alerts', 'EndpointSettings', 'SubscriberPortal', 'SharedCapture'].map(n => './pages/' + n + '.tsx'));
function unmountedPages(registrations: Record<string, string>) {
  const mounted = new Set<string>();
  for (const [file, source] of Object.entries(registrations)) {
    const base = new URL(file, 'https://inventory.invalid/');
    for (const [, target] of source.matchAll(/import\(['"]([^'"]+)['"]\)/g)) {
      const path = '.' + new URL(target!, base).pathname;
      mounted.add(path.endsWith('.tsx') ? path : path + '.tsx');
    }
  }
  return Object.keys(sources).filter(f => f.startsWith('./pages/') && !outsideShellRouter.has(f) && !mounted.has(f));
}

// Discover app patterns consumed by real pages and literal bookmarks emitted
// by components, independently of the feature registrations.
function missingRegistrations(registry: Destination[]) {
  const routes = registry.flatMap(d => d.routes);
  const missing = new Set<string>();
  for (const source of Object.values(sources)) {
    for (const [, pattern] of source.matchAll(/useParams\('(\/app\/[^']+)'\)/g)) {
      // Settings implements separate permissions on its concrete tab paths.
      if (pattern === '/app/settings/:section?') {
        for (const [, section] of source.matchAll(/section === '([^']+)'/g)) {
          const tab = '/app/settings/' + section;
          if (!routes.some(r => matchPath(r.pattern, tab))) missing.add(tab);
        }
        continue;
      }
      if (!routes.some(r => r.pattern === pattern)) missing.add(pattern!);
    }
    for (const [, bookmark] of source.matchAll(/(?:to=|navigate\()['"](\/app\/[^'"`]+)['"]/g)) {
      const path = bookmark!.split('?')[0]!;
      if (!routes.some(r => matchPath(r.pattern, path))) missing.add(path);
    }
  }
  return [...missing].sort();
}

describe('product navigation', () => {
  it('covers the links and detail route patterns used by implemented pages', () => {
    expect(unmountedPages(manifests)).toEqual([]);
    const { './pages/Reference.navigation.ts': reference, ...withoutReference } = manifests;
    expect(reference).toBeDefined();
    expect(unmountedPages(withoutReference)).toEqual(['./pages/ApiReference.tsx']);
    expect(missingRegistrations(destinations)).toEqual([]);
    expect(missingRegistrations(destinations.filter(d => d.to !== '/app/mocks'))).toContain('/app/mocks/:mock?/:tab?/:event?');
  });

  it('registers existing destinations in the five product sections', () => {
    expect(sections).toEqual(['Develop', 'Automate', 'Verify', 'Operate', 'Manage']);
    const expected = {
      Develop: ['Inbox', 'HTTP Client', 'Proxy', 'Mocks', 'API reference', 'Tunnels'],
      Automate: ['Routes', 'Destinations', 'Mappings', 'Publishing', 'Gateway', 'Workflows', 'Schedules'],
      Verify: ['Tests', 'Replays', 'Contracts', 'Performance'],
      Operate: ['Monitoring', 'Incidents', 'Operations', 'Deliveries'],
      Manage: ['Configuration', 'Settings'],
    };
    for (const section of sections) {
      expect(destinations.filter(d => d.section === section).map(d => d.label)).toEqual(expect.arrayContaining(expected[section]));
    }
    for (const role of ['viewer', 'member', 'admin', 'owner'] as const) {
      const links = pageCommands({ role }).map(c => c.to);
      expect(new Set(links).size).toBe(links.length);
      for (const to of links) expect(resolveDestination(to.split('?')[0]!, { role })?.Page).toBeDefined();
    }
    for (const d of destinations) {
      expect(resolveDestination(d.to, owner)?.destination).toBe(d);
      expect(pageCommands(owner).map(c => c.to)).toContain(d.to);
    }
  });

  it('preserves deep links, query shortcuts, and settings visibility', () => {
    const bookmarks = [
      ['/app/events/event-id', 'Inbox'], ['/app/compare/left/right', 'Inbox'],
      ['/app/inbox/source/settings?tab=routes', 'Inbox'], ['/app/routes/route-id', 'Routes'],
      ['/app/mocks/mock-id/requests/event-id', 'Mocks'], ['/app/proxy/route-id/exchange-id', 'Proxy'], ['/app/tests/cases/case-id', 'Tests'],
      ['/app/settings', 'Settings'], ['/app/deliveries/delivery-id?status=dead', 'Deliveries'],
    ];
    for (const [bookmark, label] of bookmarks) {
      expect(resolveDestination(bookmark!.split('?')[0]!, viewer)?.destination.label).toBe(label);
    }
    expect(resolveDestination('/app/events/%', viewer)).toBeUndefined();
    expect(pageCommands(viewer)).toContainEqual(expect.objectContaining({ label: 'Dead letters', to: '/app/deliveries?status=dead' }));
    for (const tab of ['alerts', 'audit', 'environments', 'secrets']) {
      const path = '/app/settings/' + tab;
      expect(resolveDestination(path, viewer)).toBeUndefined();
      expect(pageCommands(viewer).map(c => c.to)).not.toContain(path);
      expect(pageCommands({ role: 'admin' }).map(c => c.to)).toContain(path);
    }
  });
});

it('restricts enrollment returns to workspace bookmarks', () => {
  const bookmark = '/app/deliveries?status=dead&name=a%2Fb#attempts';
  expect(safeNext(bookmark, 'workspace')).toBe(bookmark);
  for (const next of [null, 'https://example.com/app/inbox', '//example.com/app/inbox', '/app/%2e%2e/account/security', '/invite/token', '/account/security']) {
    expect(safeNext(next, 'workspace')).toBe('/app/inbox');
  }
  const enrollment = '/account/security?next=' + encodeURIComponent(bookmark);
  expect(safeNext(enrollment)).toBe(enrollment);
});
