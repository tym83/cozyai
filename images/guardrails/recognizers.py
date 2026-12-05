"""Presidio recognizers with deterministic validation; no network/NLP downloads."""
import re
from presidio_analyzer import Pattern, PatternRecognizer


def digits(text):
    return re.sub(r"[ -]", "", text)


def luhn(text):
    value = digits(text)
    if not value.isascii() or not value.isdigit() or len(set(value)) == 1:
        return False
    total = 0
    for index, char in enumerate(reversed(value)):
        n = int(char)
        if index % 2:
            n = n * 2
            if n > 9:
                n -= 9
        total += n
    return total % 10 == 0


def kz_checksum(text):
    if len(text) != 12 or not text.isascii() or not text.isdigit():
        return False
    for weights in (range(1, 12), (3, 4, 5, 6, 7, 8, 9, 10, 11, 1, 2)):
        check = sum(int(n) * w for n, w in zip(text[:11], weights)) % 11
        if check != 10:
            return check == int(text[-1])
    return False


def iin(text):
    # Do not infer date/sex from IIN: identifiers are immutable and historical
    # allocation rules do not validate every currently issued identifier.
    return kz_checksum(text)


def bin_number(text):
    return kz_checksum(text) and 1 <= int(text[2:4]) <= 12 and text[4] in "456"


IBAN_LENGTHS = {"AL":28,"AD":24,"AT":20,"AZ":28,"BH":22,"BE":16,"BA":20,
               "BR":29,"BG":22,"CR":22,"HR":21,"CY":28,"CZ":24,"DK":18,
               "DO":28,"EE":20,"FO":18,"FI":18,"FR":27,"GE":22,"DE":22,
               "GI":23,"GR":27,"GL":18,"GT":28,"HU":28,"IS":26,"IE":22,
               "IL":23,"IT":27,"JO":30,"KZ":20,"XK":20,"KW":30,"LV":21,
               "LB":28,"LI":21,"LT":20,"LU":20,"MK":19,"MT":31,"MR":27,
               "MU":30,"MD":24,"MC":27,"ME":22,"NL":18,"NO":15,"PK":24,
               "PS":29,"PL":28,"PT":25,"QA":29,"RO":24,"SM":27,"SA":24,
               "RS":22,"SK":24,"SI":19,"ES":24,"SE":24,"CH":21,"TN":24,
               "TR":26,"AE":23,"GB":22,"VA":22,"VG":24,"UA":29,"SC":31,
               "ST":25,"SV":28,"TL":23,"LC":32,"IQ":23,"BY":28,"EG":29}

def iban(text):
    value = text.replace(" ", "").upper()
    # ISO 13616 length constraints; unsupported countries are rejected.
    if IBAN_LENGTHS.get(value[:2]) != len(value) or not value[2:4].isdigit():
        return False
    remainder = 0
    for c in value[4:] + value[:4]:
        if c not in "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ":
            return False
        for d in str(ord(c) - 55) if c.isalpha() else c:
            remainder = (remainder * 10 + int(d)) % 97
    return remainder == 1


def ssn(text):
    n = digits(text)
    return n[:3] not in ("000", "666") and int(n[:3]) < 900 and n[3:5] != "00" and n[5:] != "0000"


class CheckedRecognizer(PatternRecognizer):
    def __init__(self, entity, pattern, check):
        super().__init__(supported_entity=entity, patterns=[Pattern(entity, pattern, .85)])
        self.check = check

    def validate_result(self, pattern_text):
        return self.check(pattern_text)


def recognizers():
    return [
        CheckedRecognizer("KZ_IIN", r"(?<!\w)[0-9]{12}(?!\w)", iin),
        CheckedRecognizer("KZ_BIN", r"(?<!\w)[0-9]{12}(?!\w)", bin_number),
        CheckedRecognizer("AE_ID", r"(?<!\w)784-?[0-9]{4}-?[0-9]{7}-?[0-9](?!\w)", luhn),
        CheckedRecognizer("US_SSN", r"(?<!\w)[0-9]{3}-?[0-9]{2}-?[0-9]{4}(?!\w)", ssn),
        CheckedRecognizer("IBAN", r"(?<!\w)(?:" + "|".join(country + r"[0-9]{2}(?: ?[A-Z0-9]){" + str(length-4) + "}" for country, length in IBAN_LENGTHS.items()) + r")(?!\w)", iban),
        CheckedRecognizer("CREDIT_CARD", r"(?<!\w)(?:[0-9][ -]?){12,18}[0-9](?!\w)", luhn),
        PatternRecognizer(supported_entity="EMAIL_ADDRESS", patterns=[Pattern("email", r"(?<![\w.+-])[\w.+-]+@[\w-]+(?:\.[\w-]+)+", .9)]),
        PatternRecognizer(supported_entity="PHONE_NUMBER", patterns=[
            Pattern("phone", r"(?<!\w)\+[1-9][0-9 ()-]{7,20}[0-9](?!\w)", .85),
            Pattern("kz domestic", r"(?<!\w)8[ (]*7[0-9]{2}[ )-]*[0-9]{3}[ -]*[0-9]{2}[ -]*[0-9]{2}(?!\w)", .85),
        ]),
        PatternRecognizer(supported_entity="KZ_PASSPORT", patterns=[Pattern("passport", r"(?<!\w)N[0-9]{8}(?!\w)", .85)]),
    ]


def scan(text):
    results = []
    for recognizer in recognizers():
        results.extend(recognizer.analyze(text, recognizer.supported_entities))
    return [r for r in results if r.score > 0]


def redact(text, actions):
    spans = []
    for result in scan(text):
        action = actions.get(result.entity_type, "block")
        if action == "block":
            return "block", text
        if action == "mask":
            spans.append((result.start, result.end))
    # Merge overlaps before replacement, so a card/phone or BIN/IIN overlap
    # cannot restore characters removed by another recognizer.
    merged = []
    for start, end in sorted(spans):
        if merged and start <= merged[-1][1]:
            merged[-1] = (merged[-1][0], max(end, merged[-1][1]))
        else:
            merged.append((start, end))
    for start, end in reversed(merged):
        text = text[:start] + "[REDACTED]" + text[end:]
    return ("mask" if merged else "allow"), text
