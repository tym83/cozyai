import unittest
from templates import validate_template


class ChatTemplates(unittest.TestCase):
    def test_data_template(self):
        validate_template("{{ messages[-1]['content'] }}{% for message in messages %}{{ message['role'] }}: {{ message['content'] | trim }}{% endfor %}")

    def test_rejects_code_and_dynamic_lookups(self):
        for template in ("{{ cycler.__init__.__globals__.os.popen('id').read() }}",
                         "{{ value | attr(name) }}", "{{ value[name] }}",
                         "{% include 'other' %}", "{{ fn() }}",
                         "{{ value['__class__'] }}", "{{ value | map(attribute=name) }}", "{{ value | sort(attribute='__class__') }}"):
            with self.subTest(template=template), self.assertRaises(ValueError):
                validate_template(template)
