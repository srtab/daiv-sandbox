import http.client
import importlib.util
import io
import urllib.parse
from pathlib import Path

import pytest

SPEC = importlib.util.spec_from_file_location("launch", Path(__file__).resolve().parents[2] / "browser" / "launch.py")
launch = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(launch)

EXTENSION = "/opt/daiv/extension/x"
BASE = "http://127.0.0.1:39222/json/new?"


class Opener:
    def __init__(self, fail: set[str] | None = None, error: Exception | None = None):
        self.requests: list[tuple[str, str]] = []
        self.timeouts: list[float] = []
        self.fail = fail or set()
        self.error = error or OSError("refused")

    def open(self, request, timeout=None):
        url = urllib.parse.unquote(request.full_url.removeprefix(BASE))
        self.timeouts.append(timeout)
        if url in self.fail:
            raise self.error
        self.requests.append((request.get_method(), request.full_url))
        return io.BytesIO()


def test_chromium_argv_passes_one_url():
    argv = launch.chromium_argv(EXTENSION, ["https://a.test/", "https://b.test/"])
    assert argv[-1] == "https://a.test/"
    assert "https://b.test/" not in argv


def test_chromium_argv_blank_without_urls():
    assert launch.chromium_argv(EXTENSION, [])[-1] == "about:blank"


def test_open_remaining_puts_each_url():
    opener = Opener()
    opened = launch.open_remaining(["https://b.test/", "https://c.test/"], opener)
    assert opener.requests == [("PUT", f"{BASE}https%3A%2F%2Fb.test%2F"), ("PUT", f"{BASE}https%3A%2F%2Fc.test%2F")]
    assert opened == ["https://b.test/", "https://c.test/"]


@pytest.mark.parametrize("url", ["https://a.test/p q?x=1&y=%41#frag", "https://a.test/ünï"])
def test_open_remaining_quotes_urls(url):
    opener = Opener()
    launch.open_remaining([url], opener)
    [(_, full_url)] = opener.requests
    assert urllib.parse.unquote(full_url.removeprefix(BASE)) == url
    assert "#" not in full_url.removeprefix(BASE)


def test_open_remaining_skips_failures(capsys):
    urls = ["https://a.test/", "https://b.test/", "https://c.test/"]
    assert launch.open_remaining(urls, Opener(fail={urls[1]})) == [urls[0], urls[2]]
    assert "tab 2 (b.test)" in capsys.readouterr().err


def test_open_remaining_skips_http_exceptions(capsys):
    urls = ["https://a.test/", "https://b.test/"]
    opener = Opener(fail={urls[0]}, error=http.client.BadStatusLine("x"))
    assert launch.open_remaining(urls, opener) == [urls[1]]


def test_open_remaining_logs_no_query_string(capsys):
    url = "https://a.test/p?token=s3cret#frag"
    launch.open_remaining([url], Opener(fail={url}))
    err = capsys.readouterr().err
    assert "s3cret" not in err
    assert "token" not in err
    assert "a.test" in err


def test_open_remaining_honours_the_deadline(capsys):
    now = [100.0]
    urls = ["https://a.test/", "https://b.test/", "https://c.test/"]

    class SlowOpener(Opener):
        def open(self, request, timeout=None):
            now[0] += 3
            return super().open(request, timeout)

    opener = SlowOpener()
    opened = launch.open_remaining(urls, opener, deadline=104.0, clock=lambda: now[0])
    assert opened == urls[:2]
    assert opener.timeouts == [4.0, 1.0]
    assert "skipped 1 tab" in capsys.readouterr().err
