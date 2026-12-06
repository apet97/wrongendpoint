import type { ComponentType } from 'react';
import { atLeast, type Workspace } from './api';
import { matchPath } from './router';

export const sections = ['Develop', 'Automate', 'Verify', 'Operate', 'Manage'] as const;
type Role = Workspace['role'];

interface Journey {
  label: string;
  to: string;
  minRole?: Role;
}

export interface Destination extends Journey {
  icon: ComponentType;
  section: typeof sections[number];
  paletteLabel?: string;
  routes: { pattern: string; Page: ComponentType; minRole?: Role }[];
  shortcuts?: Journey[];
}

// Each feature supplies its own links and lazy page components.
const modules = import.meta.glob<Destination[]>('./pages/**/*.navigation.ts', { eager: true, import: 'default' });
export const destinations = Object.values(modules).flat();

export function visible(journey: { minRole?: Role }, workspace: Pick<Workspace, 'role'>) {
  return atLeast(workspace, journey.minRole ?? 'viewer');
}

export function resolveDestination(path: string, workspace: Pick<Workspace, 'role'>) {
  for (const destination of destinations) {
    if (!visible(destination, workspace)) continue;
    const route = destination.routes.find(r => matchPath(r.pattern, path));
    if (route && visible(route, workspace)) return { destination, Page: route.Page };
  }
}

export function pageCommands(workspace: Pick<Workspace, 'role'>) {
  return destinations.filter(d => visible(d, workspace)).flatMap(d => [
    { to: d.to, label: d.paletteLabel ?? d.label, icon: d.icon },
    ...(d.shortcuts ?? []).filter(s => visible(s, workspace)).map(s => ({ ...s, icon: d.icon })),
  ]);
}
