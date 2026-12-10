"""Parse chat templates without rendering them or importing model code."""
import json
from jinja2 import nodes
from jinja2.sandbox import ImmutableSandboxedEnvironment

SAFE_FILTERS = {'abs', 'capitalize', 'default', 'escape', 'e', 'first', 'float',
                'int', 'join', 'last', 'length', 'list', 'lower', 'replace',
                'reverse', 'round', 'safe', 'sort', 'string', 'sum', 'title',
                'tojson', 'trim', 'unique', 'upper'}


def safe_index(node):
    if isinstance(node, nodes.Const):
        return isinstance(node.value, (str, int)) and not (isinstance(node.value, str) and node.value.startswith('_'))
    if isinstance(node, nodes.Neg):
        return isinstance(node.node, nodes.Const) and isinstance(node.node.value, int)
    # Qwen tool-message grouping uses adjacent message indices. Admit only
    # Jinja loop counters and constant integer offsets, never data-driven keys.
    if isinstance(node, nodes.Getattr):
        return isinstance(node.node, nodes.Name) and node.node.name == 'loop' and node.attr in {'index', 'index0', 'revindex', 'revindex0'}
    if isinstance(node, (nodes.Add, nodes.Sub)):
        return (isinstance(node.right, nodes.Const) and type(node.right.value) is int
                and isinstance(node.left, nodes.Getattr) and safe_index(node.left))
    if isinstance(node, nodes.Slice):
        return all(part is None or safe_index(part) for part in (node.start, node.stop, node.step))
    return False


def validate_template(template):
    if not isinstance(template, str) or len(template) > 1024 * 1024:
        raise ValueError('invalid chat template')
    tree = ImmutableSandboxedEnvironment().parse(template)
    for node in tree.find_all(nodes.Node):
        if isinstance(node, (nodes.Import, nodes.FromImport, nodes.Include, nodes.Extends)):
            raise ValueError('chat template may not load other templates')
        if isinstance(node, nodes.Name) and node.name.startswith('_'):
            raise ValueError('private template name')
        if isinstance(node, nodes.Getattr) and node.attr.startswith('_'):
            raise ValueError('private template attribute')
        if isinstance(node, nodes.Getitem):
            if not safe_index(node.arg):
                raise ValueError('dynamic or private template lookup')
        if isinstance(node, nodes.Call):
            call = node.node
            safe = isinstance(call, nodes.Name) and call.name in {'raise_exception', 'range', 'dict', 'namespace'}
            safe = safe or (isinstance(call, nodes.Getattr) and call.attr in {'strip', 'lstrip', 'rstrip', 'lower', 'upper', 'items', 'keys', 'values'})
            if not safe:
                raise ValueError('unsupported template call')
        if isinstance(node, nodes.Keyword) and node.key == 'attribute' and not safe_index(node.value):
            raise ValueError('dynamic or private filter attribute')
        if isinstance(node, nodes.Filter) and node.name not in SAFE_FILTERS:
            raise ValueError('unsupported template filter')


def validate_chat_templates(root):
    for path in root.rglob('*'):
        if not path.is_file():
            continue
        if path.suffix in {'.jinja', '.jinja2'}:
            if path.stat().st_size > 1024 * 1024:
                raise ValueError('chat template is too large')
            validate_template(path.read_text())
        elif path.name == 'tokenizer_config.json':
            if path.stat().st_size > 16 * 1024 * 1024:
                raise ValueError('tokenizer configuration is too large')
            template = json.loads(path.read_text()).get('chat_template')
            if template is None:
                continue
            if isinstance(template, list):
                for entry in template:
                    validate_template(entry['template'])
            else:
                validate_template(template)
