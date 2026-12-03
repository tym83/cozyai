import unittest
from templates import validate_template


class ChatTemplates(unittest.TestCase):
    def test_data_template(self):
        validate_template("{{ messages[-1]['content'] }}{% for message in messages %}{{ message['role'] }}: {{ message['content'] | trim }}{% endfor %}")

    def test_adjacent_loop_message_indices(self):
        validate_template("{% for message in messages %}{{ messages[loop.index0 - 1].role }}{{ messages[loop.index0 + 1].content }}{% endfor %}")

    def test_rejects_code_and_dynamic_lookups(self):
        for template in ("{{ cycler.__init__.__globals__.os.popen('id').read() }}",
                         "{{ value | attr(name) }}", "{{ value[name] }}", "{{ value[loop.index0 + name] }}", "{{ value[message.index0 - 1] }}",
                         "{% include 'other' %}", "{{ fn() }}",
                         "{{ value['__class__'] }}", "{{ value | map(attribute=name) }}", "{{ value | sort(attribute='__class__') }}"):
            with self.subTest(template=template), self.assertRaises(ValueError):
                validate_template(template)
