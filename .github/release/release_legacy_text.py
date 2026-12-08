"""Text formats shipped by Debian's Vim and Perl packages."""

import re


VIM = "usr/share/vim/vim90/"
PERL_ENCODE = re.compile(
    r"usr/lib/(?:x86_64|aarch64)-linux-gnu/perl/[\d.]+/Encode/(?:CJKConstants|JP/H2Z)\.pm"
)
PERL_DOC = re.compile(r"usr/share/perl/[\d.]+/(?:diagnostics\.pm|perl5db\.pl)")
CONTROL = re.compile(rb"[\x00-\x08\x0b\x0e-\x1f\x7f]")
UNICODE_CONTROL = re.compile("[\u007f-\u009f]")
BIG5_TUTOR = re.compile(rb"(?:[\t\n\r\x20-\x7e]+|[\x81-\xfe][\x40-\x7e\x80-\xfe])")
NON_ASCII = re.compile(rb"[\x80-\xff]+")
VIM_CONTROLS = {
    "autoload/netrw.vim": b"\x18",
    "autoload/paste.vim": b"\x1b",
    "debian.vim": b"\x1b",
    "doc/options.txt": b"\x1b",
    "doc/os_390.txt": b"\x1b",
    "doc/version6.txt": b"\x1b",
    "ftplugin/spec.vim": b"\x01",
    "indent/clojure.vim": b"\x06",
    "indent/dictconf.vim": b"\x08",
    "indent/dictdconf.vim": b"\x08",
    "indent/matlab.vim": b"\x06",
    "indent/ps1.vim": b"\x08",
    "keymap/croatian_cp1250.vim": b"\x16",
    "keymap/croatian_iso-8859-2.vim": b"\x16",
    "keymap/croatian_utf-8.vim": b"\x16",
    "macros/hanoi/hanoi.vim": b"\x1b",
    "macros/life/life.vim": b"\x16\x1b",
    "macros/maze/maze_mac": b"\x16\x1b",
    "macros/urm/urm": b"\x16\x1b",
    "macros/urm/urm.vim": b"\x16\x1b",
    "pack/dist/opt/matchit/autoload/matchit.vim": b"\x16",
    "syntax/vim.vim": b"\x01\x08\x0b\x0f\x1f",
}
VIM_CODECS = {
    "932": "cp932", "936": "cp936", "950": "cp950", "1250": "cp1250",
    "latin1": "latin1", "latin2": "iso8859_2",
    "euc-jp": "euc_jp", "euckr": "euc_kr",
    "cp737": "cp737", "cp1250": "cp1250", "cp1251": "cp1251",
    "cp1253": "cp1253", "cp1254": "cp1254", "cp1255": "cp1255",
    "iso-8859-2": "iso8859_2", "iso-8859-5": "iso8859_5", "iso-8859-7": "iso8859_7",
    "iso-8859-8": "iso8859_8", "iso-8859-9": "iso8859_9",
    "koi8-r": "koi8_r", "koi8-u": "koi8_u",
}
VIM_CODECS_BY_PATH = {
    "keymap/accents.vim": "latin1", "keymap/canfr-win.vim": "latin1",
    "keymap/esperanto_utf-8.vim": "iso8859_3",
    "keymap/greek_utf-8.vim": "iso8859_7", "keymap/hebrewp_utf-8.vim": "cp1255",
    "lang/menu_ca.utf-8.vim": "latin1", "lang/menu_ca_es.utf-8.vim": "latin1",
    "lang/menu_pt_br.vim": "latin1", "lang/menu_pt_pt.vim": "latin1",
    "lang/menu_pt_pt.utf-8.vim": "latin1", "syntax/hollywood.vim": "latin1",
}
TUTOR_CODECS = {
    **dict.fromkeys(("bar", "ca", "da", "de", "es", "fr", "it", "nb", "nl", "no", "pt", "sv"), "latin1"),
    **dict.fromkeys(("cs", "hr", "hu", "pl", "sk"), "iso8859_2"),
    **dict.fromkeys(("cs.cp1250", "hr.cp1250", "hu.cp1250", "pl.cp1250", "sk.cp1250", "sr.cp1250"), "cp1250"),
    "el": "iso8859_7", "el.cp737": "cp737", "eo": "iso8859_3", "ja.euc": "euc_jp", "ja.sjis": "cp932",
    "ko.euc": "euc_kr", "ru": "koi8_r", "ru.cp1251": "cp1251", "tr.iso9": "iso8859_9",
    "zh.big5": "big5-extended", "zh.euc": "cp936",
}


def project_legacy_text(path, data):
    codec = None
    controls = b""
    if path.startswith(VIM):
        relative = path.removeprefix(VIM)
        controls = VIM_CONTROLS.get(relative, b"")
        if relative.startswith("tutor/tutor.") and data.lstrip().startswith(b"===="):
            codec = TUTOR_CODECS.get(relative.removeprefix("tutor/tutor."))
        if data.lstrip().startswith(b'"'):
            codec = VIM_CODECS_BY_PATH.get(relative)
            if relative.startswith(("keymap/", "lang/menu_")) and relative.endswith(".vim"):
                name = re.split(r"[_.]", relative[:-4].replace("iso_8859-", "iso-8859-"))[-1]
                codec = VIM_CODECS.get(name, codec)
    elif PERL_ENCODE.fullmatch(path) and data.startswith(b"#\n#"):
        codec = "euc_jp"
    elif PERL_DOC.fullmatch(path):
        controls = b"\x07"
    if not (codec or controls) or b"\n" not in data:
        return None
    if len(data) > 2 * 1024 * 1024:
        raise ValueError("legacy release text exceeds the scan limit")
    if any(match[0] not in controls for match in CONTROL.finditer(data)):
        raise ValueError("unexpected control in legacy release text")
    try:
        decoded = data.decode("utf-8")
    except UnicodeError:
        if codec is None:
            raise ValueError("unsupported legacy release encoding") from None
        if codec == "big5-extended":
            # This tutor includes user-defined two-byte Big5 characters that
            # Python cannot map to Unicode. Validate framing and retain ASCII.
            offset = 0
            while offset < len(data):
                match = BIG5_TUTOR.match(data, offset)
                if not match:
                    raise ValueError("invalid Big5 release text") from None
                offset = match.end()
            return NON_ASCII.sub(b"\n", data)
        decoded = data.decode(codec)
    if UNICODE_CONTROL.search(decoded):
        raise ValueError("unexpected Unicode control in legacy release text")
    return CONTROL.sub(b"\n", decoded.encode("utf-8"))
