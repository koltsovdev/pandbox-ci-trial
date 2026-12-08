"""Apply data-only publication rules supplied to the release audit."""

from dataclasses import dataclass
import hashlib
import io
import json
import re


RULE = re.compile(r"internal-[a-z0-9-]{1,64}")
HEX = re.compile(r"[a-f0-9]{64}")
RECAP_PROMPT = "internal/sessionrecap/editorial.mjs"
RECAP_PROMPT_SHA = "sha256:e57b3988f16d9a1e5274b352b1766015ceff9e6e846266ec71513eb09e9f935a"
RECAP_EXAMPLE_LINE_SHA = "121126d4b978f323dd42ab3f9a0732df51e291ffdb400b076d5f066f17427c2a"
PERL_COLLATION_PATHS = frozenset(
    f"usr/lib/{arch}-linux-gnu/perl/5.36.0/Unicode/Collate/Locale.pm" for arch in ("aarch64", "x86_64")
)
PERL_COLLATION_SHA = "sha256:b024748eab05f385c31ca5c2e25540c8ff1d83529678a14e52c80890699acce4"
PERL_COLLATION_LINE_SHA = "9a3d6568c4fdbd683e1cacbfaa62118054e14d3775d228e988c3b5c87fdd600e"


class PolicyError(ValueError):
    pass


class MarkerFound(ValueError):
    pass


def is_exact_line(text, match, digest):
    start = text.rfind("\n", 0, match.start())
    end = text.find("\n", match.end())
    if start < 0 or end < 0:
        return False
    return hashlib.sha256(text[start + 1:end].encode("utf-8")).hexdigest() == digest


def distinct_keys(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise PolicyError("invalid marker policy")
    return fields


def marker_rules(policy):
    if (not isinstance(policy, dict) or set(policy) != {"version", "rules"}
            or type(policy["version"]) is not int or policy["version"] != 1):
        raise PolicyError("invalid marker policy")
    rules = policy["rules"]
    if not isinstance(rules, dict) or not rules:
        raise PolicyError("empty or invalid marker policy rules")
    for rule, markers in rules.items():
        if (not RULE.fullmatch(rule) or not isinstance(markers, list) or not markers
                or any(not isinstance(marker, str) or not marker.strip()
                       or not marker.isascii() or not marker.isprintable() for marker in markers)):
            raise PolicyError("invalid marker policy rule")
    return {rule: tuple(marker.lower().encode("ascii") for marker in markers) for rule, markers in rules.items()}


def finding(rule, digest):
    return json.dumps({"rule_id": rule, "object_digest": digest})


class MarkerScan:
    def __init__(self, rules, contexts=None):
        self.overlap = max(len(marker) for markers in rules.values() for marker in markers) + 1
        self.rules = dict(rules)
        self.contexts = {}
        for rule, patterns in (contexts or {}).items():
            terms = tuple(sorted(patterns.keys() & set(self.rules.get(rule, ()))))
            if terms:
                self.rules[rule] = tuple(marker for marker in self.rules[rule] if marker not in terms)
                self.contexts[rule] = terms, re.compile(b"|".join(patterns[term] for term in terms))

    def scan(self, stream):
        digest = hashlib.sha256()
        found = set()
        tail = b""
        truncated = False
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(block)
            window = tail + block.lower()
            for rule, markers in self.rules.items():
                if rule not in found and any(marker in window for marker in markers):
                    found.add(rule)
            for rule, (terms, pattern) in self.contexts.items():
                if rule not in found and any(term in window for term in terms) and pattern.search(window, int(truncated)):
                    found.add(rule)
            truncated = truncated or len(window) > self.overlap
            tail = window[-self.overlap:]
        for rule, (_, pattern) in self.contexts.items():
            if pattern.search(tail + b"\0", int(truncated)):
                found.add(rule)
        return "sha256:" + digest.hexdigest(), found

    def require_content(self, stream):
        digest, rules = self.scan(stream)
        if rules:
            raise MarkerFound(finding(min(rules), digest))

    def require_bytes(self, data):
        self.require_content(io.BytesIO(data))

    def require_json(self, data):
        self.require_bytes(json.dumps(data, ensure_ascii=False).encode())


@dataclass(frozen=True)
class AuditPolicy:
    markers: MarkerScan
    references: tuple
    license_line: tuple
    sha256: str

    def marker_matches(self, path, data, *, allow_license):
        digest, found = self.markers.scan(io.BytesIO(data))
        rule, line = self.license_line
        if allow_license and path == "LICENSE" and rule in found:
            lines = data.split(b"\n")
            if lines.count(line) == 1:
                lines[lines.index(line)] = b" " * len(line)
                _, remaining = self.markers.scan(io.BytesIO(b"\n".join(lines)))
                if rule not in remaining:
                    found.remove(rule)
        return digest, found

    def reference_matches(self, path, data, digest, *, payload):
        text = data.decode("utf-8", errors="replace")
        found = set()
        for rule, regex, exception in self.references:
            if not payload and (path, digest) == exception:
                continue
            if payload and path == "app/pandbox" and exception == (RECAP_PROMPT, RECAP_PROMPT_SHA):
                # The linked public recap prompt contains an approved example.
                # Allow only one match in the exact surrounding line.
                references = regex.finditer(text)
                first = next(references, None)
                matches = first is not None and (not is_exact_line(text, first, RECAP_EXAMPLE_LINE_SHA)
                                                 or next(references, None) is not None)
            elif payload and path in PERL_COLLATION_PATHS and digest == PERL_COLLATION_SHA:
                # Debian's Perl collation table lists a locale code and its weight.
                matches = any(not is_exact_line(text, match, PERL_COLLATION_LINE_SHA)
                              for match in regex.finditer(text))
            else:
                matches = regex.search(text) is not None
            if matches:
                found.add(rule)
        return found

    def payload_rules(self, path, data, *, allow_license):
        digest, found = self.marker_matches(path, data, allow_license=allow_license)
        found.update(self.reference_matches(path, data, digest, payload=True))
        return digest, found

    def source_rules(self, path, data):
        digest, found = self.marker_matches(path, data, allow_license=True)
        found.update(self.reference_matches(path, data, digest, payload=False))
        return digest, found

    def require_source(self, root, entries):
        from release_png import projections

        for path in entries:
            self.markers.require_bytes(path.encode("ascii"))
            raw = (root / path).read_bytes()
            digest, found = self.source_rules(path, raw)
            if path.endswith(".png"):
                for variant in projections(raw):
                    _, matches = self.source_rules(path, variant)
                    found.update(matches)
            if found:
                raise MarkerFound(finding(min(found), digest))


def read_audit_policy(secret):
    if not isinstance(secret, str) or not 0 < len(secret.encode("utf-8")) <= 49152:
        raise PolicyError("missing or oversized release audit policy")
    try:
        policy = json.loads(secret, object_pairs_hook=distinct_keys)
        if (set(policy) != {"schema", "markers", "contexts", "references", "license_line"}
                or type(policy["schema"]) is not int or policy["schema"] != 1):
            raise ValueError
        rules = marker_rules(policy["markers"])
        contexts = {
            rule: {term.lower().encode("ascii"): pattern.encode("ascii") for term, pattern in mappings.items()}
            for rule, mappings in policy["contexts"].items()
        }
        if not contexts or not all(rule in rules and patterns for rule, patterns in contexts.items()):
            raise ValueError
        references = []
        for ref in policy["references"]:
            if set(ref) != {"rule", "pattern", "ignore_case", "multiline", "exception"}:
                raise ValueError
            if (not RULE.fullmatch(ref["rule"]) or not ref["pattern"]
                    or type(ref["ignore_case"]) is not bool or type(ref["multiline"]) is not bool):
                raise ValueError
            flags = (re.IGNORECASE if ref["ignore_case"] else 0) | (re.MULTILINE if ref["multiline"] else 0)
            exception = ref["exception"]
            if exception is not None:
                if set(exception) != {"path", "sha256"} or not HEX.fullmatch(exception["sha256"]):
                    raise ValueError
                exception = (exception["path"], "sha256:" + exception["sha256"])
            references.append((ref["rule"], re.compile(ref["pattern"], flags), exception))
        license_line = policy["license_line"]
        if (not references or set(license_line) != {"rule", "text"}
                or license_line["rule"] not in rules or not license_line["text"] or "\n" in license_line["text"]):
            raise ValueError
        return AuditPolicy(MarkerScan(rules, contexts), tuple(references),
                           (license_line["rule"], license_line["text"].encode("utf-8")),
                           hashlib.sha256(secret.encode("utf-8")).hexdigest())
    except (AttributeError, KeyError, TypeError, ValueError, re.error, RecursionError):
        raise PolicyError("invalid release audit policy") from None
