"""Remove the reviewed UI tree from the API-only qualification image.

Run only in an isolated image build. This is not production image or UI approval.
Version/content drift and non-regular files fail before any removal.
"""
import hashlib
import importlib.metadata
import json
import pathlib
import shutil
import stat

VERSION = '3.18.0'
TREE = 'mlflow/server/js/build'
TREE_SHA256 = "965c4a75fc914ab7e4a713cdf808f3dc2597614c35a18c10ad48450ba25d2c47"
MAX_FILES = 4096
MAX_ENTRIES = 8192
MAX_FILE_BYTES = 64 * 1024 * 1024
MAX_TOTAL_BYTES = 256 * 1024 * 1024


def inventory(root):
    root = pathlib.Path(root).absolute()
    if root.resolve() != root or not stat.S_ISDIR(root.lstat().st_mode):
        raise ValueError('private regular UI directory required')
    files = []
    total = 0
    for index, path in enumerate(root.rglob('*')):
        if index >= MAX_ENTRIES:
            raise ValueError('UI entry count exceeded')
        mode = path.lstat().st_mode
        if stat.S_ISDIR(mode):
            continue
        if not stat.S_ISREG(mode):
            raise ValueError('unexpected UI entry type')
        size = path.stat().st_size
        total += size
        if size > MAX_FILE_BYTES or total > MAX_TOTAL_BYTES or len(files) >= MAX_FILES:
            raise ValueError('UI inventory bound exceeded')
        files.append({'path': path.relative_to(root).as_posix(), 'size': size,
                      'sha256': hashlib.sha256(path.read_bytes()).hexdigest()})
    if not files:
        raise ValueError('UI tree missing or empty')
    files.sort(key=lambda record: pathlib.PurePosixPath(record['path']))
    encoded = json.dumps(files, sort_keys=True, separators=(',', ':')).encode()
    return files, hashlib.sha256(encoded).hexdigest()


def qualify(distribution, destination):
    if distribution.version != VERSION:
        raise ValueError('MLflow version changed; review required')
    root = pathlib.Path(distribution.locate_file(TREE))
    files, digest = inventory(root)
    if digest != TREE_SHA256:
        raise ValueError('MLflow UI changed; review required')
    destination = pathlib.Path(destination)
    if destination.resolve() == root.resolve() or root.resolve() in destination.resolve().parents:
        raise ValueError('receipt must be outside excluded tree')
    # Never overwrite a receipt or reuse a partially completed build output.
    destination.mkdir(parents=True, exist_ok=False)
    notice_count = 0
    for record in files:
        relative = pathlib.Path(record['path'])
        if 'license' in relative.name.lower() or 'notice' in relative.name.lower():
            target = destination / 'notices' / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(root / relative, target)
            notice_count += 1
    result = {'component': 'mlflow', 'version': VERSION, 'scope': 'api-qualification-only',
              'excluded_tree': TREE, 'tree_sha256': digest, 'files': files,
              'retained_ui_notice_files': notice_count,
              'production_image_and_ui_qualification': 'not_asserted'}
    (destination / 'manifest.json').write_text(json.dumps(result, sort_keys=True) + '\n')
    # The build stage is isolated and has no running application writers.
    shutil.rmtree(root)


if __name__ == '__main__':
    qualify(importlib.metadata.distribution('mlflow'), '/usr/share/cozyai/mlflow-ui-exclusion')
