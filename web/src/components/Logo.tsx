export function Logo({ size = 20 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 32 32" aria-hidden="true">
      <rect width="32" height="32" rx="7" fill="var(--ink)" />
      <path d="M8 11h9a4 4 0 0 1 4 4v6" fill="none" stroke="var(--ink-contrast)" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round" />
      <path d="m17 18 4 4 4-4" fill="none" stroke="#f97316" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round" />
      <circle cx="8" cy="11" r="2.2" fill="var(--ink-contrast)" />
    </svg>
  );
}
