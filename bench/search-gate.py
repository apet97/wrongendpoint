"""Check million-event API search measurements from loadtest -search-only."""

import argparse
import json
import subprocess
from pathlib import Path
from statistics import median


WORKLOADS = {'needle-7f3a9c': (400, 8), 'midterm-4b1e': (200, 4), 'payment_intent': (100, 4)}


def check(groups, regular=False):
    fixture = set()
    values = {}
    for group in ('parent', 'index', 'candidate'):
        runs = groups[group]
        if len(runs) < 3:
            raise ValueError(f'{group}: need at least three runs')
        terms = ['needle-7f3a9c'] if group == 'index' else list(WORKLOADS)
        by_term = {term: [] for term in terms}
        for run in runs:
            fixture.add((run['events_stored'], run['machine'], run['postgres'], run['go_version']))
            if regular and run['events_stored'] != 21_520:
                raise ValueError('regular fixture must have exactly 21520 events')
            if not regular and run['events_stored'] < 1_000_000:
                raise ValueError('need at least one million events')
            if sorted(s['name'] for s in run['scenarios']) != sorted(terms):
                raise ValueError(f'{group}: unexpected workloads')
            for s in run['scenarios']:
                if s['errors'] or (s['requests'], s['concurrency']) != WORKLOADS[s['name']]:
                    raise ValueError(f'{group}: failed or incomplete workload {s["name"]}')
                if not (0 < s['p50_ms'] <= s['p95_ms']):
                    raise ValueError(f'{group}: invalid percentiles')
                by_term[s['name']].append(s)
        for term, samples in by_term.items():
            p50 = median(s['p50_ms'] for s in samples)
            p95 = max(s['p95_ms'] for s in samples)
            values[group, term] = (p50, p95)
            print(f'{group:9s}  {term:15s}  runs {len(samples)}  median p50 {p50:7.3f} ms  worst p95 {p95:7.3f} ms')
    if len(fixture) != 1:
        raise ValueError('compare the same fixture size, machine and versions')
    gates = {
        'rare p50 <= 1.2x index-only': values['candidate', 'needle-7f3a9c'][0] <= 1.2 * values['index', 'needle-7f3a9c'][0],
        'common p50 <= 3 ms': values['candidate', 'payment_intent'][0] <= 3,
        '2% p50 <= parent': values['candidate', 'midterm-4b1e'][0] <= values['parent', 'midterm-4b1e'][0],
        'all candidate p95 <= 50 ms': all(values['candidate', term][1] <= 50 for term in WORKLOADS),
    }
    for name, passed in gates.items():
        print('PASS' if passed else 'FAIL', name)
    return all(gates.values())


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--regular', action='store_true', help='check the regular 21520-event benchmark instead of the million-event gate')
    parser.add_argument('--results', type=Path, help='a saved comparison JSON file')
    for name in ('parent', 'index', 'candidate'):
        parser.add_argument('--' + name, nargs='+', type=Path, help='one search.json per independent server run')
    parser.add_argument('--save', type=Path, help='save passing reports to a new file in WE_FIXTURE_OUTPUT_DIR')
    args = parser.parse_args()
    if args.results:
        groups = json.loads(args.results.read_text())
    else:
        groups = {}
        for name in ('parent', 'index', 'candidate'):
            paths = getattr(args, name)
            if not paths or len(set(p.resolve() for p in paths)) != len(paths):
                parser.error(f'provide distinct --{name} reports')
            groups[name] = [json.loads(p.read_text()) for p in paths]
    if not check(groups, args.regular):
        raise SystemExit(1)
    if args.save:
        saved = subprocess.run(
            ["go", "run", "./internal/testutil/fixture/cmd/fixture-check", "save-report", str(args.save.absolute())],
            cwd=Path(__file__).resolve().parents[1],
            input=json.dumps(groups, indent=2) + "\n",
            text=True,
        )
        raise SystemExit(saved.returncode)
