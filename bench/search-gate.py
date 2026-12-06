"""Check million-event API search measurements from loadtest -search-only."""

import argparse
import json
import subprocess
import sys
from pathlib import Path
from statistics import median

from report_fields import (
    DATE, GO_VERSION, MACHINE, POSTGRES_VERSION, SCENARIO_MEASUREMENTS,
    measurements, reject_extra_fields, require_match, unique_object,
)

GROUPS = ('parent', 'index', 'candidate')
WORKLOADS = {'needle-7f3a9c': (400, 8), 'midterm-4b1e': (200, 4), 'payment_intent': (100, 4)}
RUN_METADATA = {'date': DATE, 'machine': MACHINE, 'go_version': GO_VERSION, 'postgres': POSTGRES_VERSION}
RUN_MEASUREMENTS = ('db_max_conns', 'idle_rss_mib', 'database_size_mib_after', 'events_stored')


def check_counts(row, fields):
    if any(type(row[key]) is not int or row[key] > 2**63 - 1 for key in fields):
        raise ValueError('invalid report count')


def validated_scenario(row):
    reject_extra_fields(row, ('name', *SCENARIO_MEASUREMENTS))
    if row['name'] not in WORKLOADS:
        raise ValueError('unexpected search workload')
    result = measurements(row, SCENARIO_MEASUREMENTS)
    check_counts(result, ('requests', 'concurrency', 'body_bytes', 'errors'))
    return {'name': row['name'], **result}


def validated_run(run):
    reject_extra_fields(run, (*RUN_METADATA, *RUN_MEASUREMENTS, 'scenarios'))
    result = measurements(run, RUN_MEASUREMENTS)
    check_counts(result, ('db_max_conns', 'events_stored'))
    for key, pattern in RUN_METADATA.items():
        require_match(pattern, run[key])
        result[key] = run[key]
    if not isinstance(run['scenarios'], list):
        raise ValueError('expected search scenarios')
    result['scenarios'] = [validated_scenario(row) for row in run['scenarios']]
    return result


def validated_comparison(groups):
    reject_extra_fields(groups, GROUPS)
    result = {}
    for name in GROUPS:
        if not isinstance(groups[name], list):
            raise ValueError('expected search runs')
        result[name] = [validated_run(run) for run in groups[name]]
    return result


def read_report(path):
    return json.loads(path.read_bytes(), object_pairs_hook=unique_object)


def check(groups, regular=False):
    fixture = set()
    values = {}
    for group in GROUPS:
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


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--regular', action='store_true', help='check the regular 21520-event benchmark instead of the million-event gate')
    parser.add_argument('--results', type=Path, help='a saved comparison JSON file')
    for name in GROUPS:
        parser.add_argument('--' + name, nargs='+', type=Path, help='one search.json per independent server run')
    parser.add_argument('--save', type=Path, help='save passing reports to a new file in WE_FIXTURE_OUTPUT_DIR')
    args = parser.parse_args()
    try:
        if args.results:
            groups = read_report(args.results)
        else:
            groups = {}
            for name in GROUPS:
                paths = getattr(args, name)
                if not paths or len(set(p.resolve() for p in paths)) != len(paths):
                    parser.error(f'provide distinct --{name} reports')
                groups[name] = [read_report(p) for p in paths]
        comparison = validated_comparison(groups)
    except (KeyError, OSError, OverflowError, RecursionError, TypeError, ValueError):
        sys.exit('Refusing search comparison')
    if not check(comparison, args.regular):
        raise SystemExit(1)
    if args.save:
        saved = subprocess.run(
            ["go", "run", "./internal/testutil/fixture/cmd/fixture-check", "save-report", str(args.save.absolute())],
            cwd=Path(__file__).resolve().parents[1],
            input=json.dumps(comparison, indent=2, allow_nan=False) + "\n",
            text=True,
        )
        raise SystemExit(saved.returncode)


if __name__ == '__main__':
    main()
