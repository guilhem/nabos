#!/usr/bin/env python3
"""Recover a CI system's runtime graph from a selected-roots report (no NAR downloads)."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import subprocess


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('report', type=Path)
    p.add_argument('output', type=Path)
    p.add_argument('--metadata-cache', required=True, type=Path)
    args = p.parse_args()
    report = json.loads(args.report.read_text())
    nodes = {item['path']: item for item in report['paths']}
    root, = (path for path in nodes if '-nixos-system-nabaztag-' in path)
    args.metadata_cache.mkdir(exist_ok=True, parents=True)

    def fetch(path):
        item = nodes[path]
        key = Path(path).name.split('-', 1)[0] + '.narinfo'
        cache = args.metadata_cache / key
        if not cache.exists():
            base = report['upstream'] if item['upstream'] else report['cachix']
            raw = subprocess.check_output(['curl', '--fail', '--silent', '--show-error',
                                           '--retry', '3', '--max-time', '30',
                                           base.rstrip('/') + '/' + key])
            cache.write_bytes(raw)
        info = dict(line.split(': ', 1) for line in cache.read_text().splitlines() if ': ' in line)
        if info['StorePath'] != path or int(info['NarSize']) != item['nar_size']:
            raise ValueError(f'Store path or NAR size mismatch: {path}')
        refs = sorted('/nix/store/' + ref for ref in info.get('References', '').split())
        return path, {'narSize': item['nar_size'], 'references': refs}

    graph = {}
    with ThreadPoolExecutor(max_workers=16) as pool:
        todo = {root}
        while todo:
            graph.update(pool.map(fetch, sorted(todo)))
            todo = {ref for path in todo for ref in graph[path]['references']} - graph.keys()
    args.output.write_text(json.dumps({'root': root, 'paths': graph}, sort_keys=True) + '\n')
    print(root, len(graph), sum(n['narSize'] for n in graph.values()))


if __name__ == '__main__':
    main()
