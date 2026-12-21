#!/usr/bin/env python3
"""Read-only structural and declared-file checks; does not execute artifact code."""
import argparse
import json
import math
import stat
import sys
from pathlib import Path

MAX_MANIFEST = 1 << 20
MAX_FILES = 256


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError('duplicate JSON object key')
        result[key] = value
    return result


def finite_number(text):
    value = float(text)
    if not math.isfinite(value):
        raise ValueError('non-finite JSON number')
    return value


def reject_constant(_):
    raise ValueError('non-finite JSON constant')


def load_manifest(path):
    if not stat.S_ISREG(path.lstat().st_mode):
        raise ValueError('manifest must be a regular file, not a symlink or device')
    with path.open('rb') as stream:
        data = stream.read(MAX_MANIFEST + 1)
    if len(data) > MAX_MANIFEST:
        raise ValueError('manifest exceeds 1 MiB')
    return json.loads(data, object_pairs_hook=unique_object,
                      parse_float=finite_number, parse_constant=reject_constant)


def validate(path):
    try:
        from jsonschema import Draft202012Validator  # noqa: F401
    except ImportError as error:
        raise ValueError('requires installed Python jsonschema; no dependencies were installed') from error
    path = Path(path).absolute()
    artifact = check_manifest(path)
    result = {'valid': True, 'manifest': str(path), 'kind': artifact.get('kind', 'scenario'),
              'declared_files': len(artifact['files']),
              'draft_filename': path.name.endswith('.draft.json'),
              'scope': 'structure, unique IDs, default types and declared files only; semantic review still required'}
    if 'environment' in artifact:
        reference = artifact['environment']
        if 'id' in reference:
            env_path = find_environment_by_id(path, reference['id'])
        else:
            env_path = resolve_environment(path, reference['path'])
        environment = check_manifest(env_path)
        if environment.get('kind') != 'environment':
            raise ValueError('environment/path must reference an artifact with kind environment')
        check_bindings(artifact, environment)
        result['environment'] = {'manifest': str(env_path), 'id': environment['id'],
                                 'declared_files': len(environment['files'])}
    return result


def find_environment_by_id(path, artifact_id):
    """Look an environment id up in the Follow workspace holding the manifest."""
    store = next((d for d in path.parents if (d / 'workspace.json').is_file()), None)
    if store is None:
        raise ValueError('environment/id needs the scenario to live in a Follow artifact workspace')
    found = []
    for candidate in sorted(store.rglob('artifact*.json')):
        if candidate.name not in ('artifact.json', 'artifact.draft.json'):
            continue
        if any(part.startswith('.') for part in candidate.relative_to(store).parts):
            continue
        try:
            with candidate.open('rb') as stream:
                if json.load(stream).get('id') == artifact_id:
                    found.append(candidate)
        except (OSError, ValueError):
            continue
    if len(found) != 1:
        raise ValueError(f'environment/id {artifact_id!r} matches {len(found)} manifests in {store}')
    return found[0]


def resolve_environment(path, reference):
    parts = reference.split('/')
    if (len(reference) > 4096 or '\\' in reference or ':' in reference or reference.startswith('/')
            or any(p in ('', '.') for p in parts) or not reference.endswith('.json')):
        raise ValueError('environment/path must be a normalized relative POSIX path to a .json manifest')
    target = path.parent
    for part in parts:
        target = target.parent if part == '..' else target / part
        if part != '..' and stat.S_ISLNK(target.lstat().st_mode):
            raise ValueError('environment/path contains a symlink')
    if target.samefile(path):
        raise ValueError('environment/path must not reference the manifest itself')
    return target


def check_bindings(artifact, environment):
    from jsonschema import Draft202012Validator
    declared = {row['id']: row['type'] for row in environment['inputs']}
    own = {row['id']: row['type'] for row in artifact['inputs']}
    for name, value in artifact['environment']['inputs'].items():
        if name not in declared:
            raise ValueError(f'environment/inputs/{name} is not an environment input')
        if isinstance(value, dict):
            if own.get(value['from_input']) != declared[name]:
                raise ValueError(f'environment/inputs/{name} must reference a scenario input of type {declared[name]}')
        elif not Draft202012Validator({'type': declared[name]}).is_valid(value):
            raise ValueError(f'environment/inputs/{name} does not match declared type {declared[name]}')


def check_manifest(path):
    from jsonschema import Draft202012Validator
    artifact = load_manifest(path)
    schema_path = Path(__file__).resolve().parent.parent / 'references/artifact.schema.json'
    schema = json.loads(schema_path.read_text())
    validator = Draft202012Validator(schema)
    error = next(validator.iter_errors(artifact), None)
    if error:
        location = '/'.join(str(part) for part in error.absolute_path) or '(root)'
        raise ValueError(f'schema {error.validator} constraint failed at {location}')
    for collection in ('inputs', 'repositories', 'procedure', 'expectations', 'provides'):
        ids = [row['id'] for row in artifact.get(collection, [])]
        if len(ids) != len(set(ids)):
            raise ValueError(f'duplicate IDs in {collection}')
    expectation_ids = {row['id'] for row in artifact['expectations']}
    for index, row in enumerate(artifact.get('provides', [])):
        if row['ready'] not in expectation_ids:
            raise ValueError(f'provides/{index}/ready must name an expectation ID')
    for index, row in enumerate(artifact['inputs']):
        if not Draft202012Validator({'type': row['type']}).is_valid(row['default']):
            raise ValueError(f'input default does not match declared type at inputs/{index}')
    if len(artifact['files']) > MAX_FILES:
        raise ValueError('declared files exceed 256')
    base = path.parent.resolve()
    for index, name in enumerate(artifact['files']):
        parts = name.split('/')
        if len(name) > 4096 or '\\' in name or ':' in name or any(p in ('', '.', '..') for p in parts):
            raise ValueError(f'files/{index} must be a normalized relative POSIX path')
        current = base
        for part_index, part in enumerate(parts):
            current /= part
            mode = current.lstat().st_mode
            if stat.S_ISLNK(mode):
                raise ValueError(f'files/{index} contains a symlink')
            if part_index < len(parts)-1 and not stat.S_ISDIR(mode):
                raise ValueError(f'files/{index} has a non-directory parent')
            if part_index == len(parts)-1 and not stat.S_ISREG(mode):
                raise ValueError(f'files/{index} must be a regular file')
        if current.samefile(path):
            raise ValueError('files must not include the manifest itself')
    return artifact


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('manifest')
    parser.add_argument('--json', action='store_true', help='print result to stdout; creates no files')
    args = parser.parse_args()
    try:
        result = validate(args.manifest)
    except (ValueError, OSError, RecursionError) as error:
        if args.json:
            print(json.dumps({'valid': False, 'error': str(error)}))
        else:
            print(f'Invalid artifact: {error}', file=sys.stderr)
        return 1
    if args.json:
        print(json.dumps(result))
    else:
        print(f"Valid {result['kind']} structure and {result['declared_files']} declared files; semantic review still required.")
        if 'environment' in result:
            env = result['environment']
            print(f"Referenced environment {env['id']} valid with {env['declared_files']} declared files: {env['manifest']}")
    return 0


if __name__ == '__main__':
    sys.exit(main())
