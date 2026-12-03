import unittest
from recognizers import bin_number, iban, iin, kz_checksum, luhn, redact, scan


def kz(prefix):
    return next(prefix + str(n) for n in range(10) if kz_checksum(prefix + str(n)))


class RecognizersTest(unittest.TestCase):
    def test_checksums(self):
        for check, good, bad in [
            (iin, kz("90010130000"), "900101300009"),
            (bin_number, kz("12054000000"), "120540000009"),
            (iban, "GB82 WEST 1234 5698 7654 32", "GB83 WEST 1234 5698 7654 32"),
            (luhn, "4111 1111 1111 1111", "4111 1111 1111 1112"),
        ]:
            self.assertTrue(check(good), good)
            self.assertFalse(check(bad), bad)
        # Primary checksum 10 invokes the second Kazakhstan weight sequence.
        self.assertTrue(kz_checksum("000000000101"))
        for value in ("KZ86125KZT5004100100", "AE070331234567890123456", "DE89370400440532013000"):
            self.assertTrue(iban(value), value)
            self.assertIn("IBAN", {r.entity_type for r in scan(value + " next account")})

    def test_entity_fixtures(self):
        emirates = next("78419901234567" + str(n) for n in range(10)
                        if luhn("78419901234567" + str(n)))
        fixtures = {"KZ_IIN": kz("90010130000"), "KZ_BIN": kz("12054000000"),
                    "AE_ID": emirates, "IBAN": "GB82WEST12345698765432",
                    "CREDIT_CARD": "4111111111111111", "US_SSN": "123-45-6789",
                    "EMAIL_ADDRESS": "test@example.org", "PHONE_NUMBER": "+77011234567",
                    "KZ_PASSPORT": "N12345678"}
        for entity, value in fixtures.items():
            with self.subTest(entity=entity):
                self.assertIn(entity, {r.entity_type for r in scan(value)})
                for prefix in ("identifier: ", "Номер: ", "Нөмірі: "):
                    actions = {name: "mask" for name in fixtures}
                    action, text = redact(prefix + value, actions)
                    self.assertEqual(action, "mask")
                    self.assertNotIn(value, text)

    def test_action_precedence(self):
        text = "4111111111111111 test@example.org"
        self.assertEqual(redact(text, {"CREDIT_CARD": "mask", "EMAIL_ADDRESS": "block"})[0], "block")
        self.assertEqual(redact("test@example.org", {"EMAIL_ADDRESS": "allow"}), ("allow", "test@example.org"))
        self.assertEqual(redact("test@example.org", {})[0], "block")


if __name__ == "__main__":
    unittest.main()
