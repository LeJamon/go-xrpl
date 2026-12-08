"""Compare how the two running nodes dispatch and diagnose HTTP RPC documents."""

import json
import sys
from urllib.error import HTTPError
from urllib.request import Request, urlopen


def request(url, body):
    req = Request(url, data=body, headers={"Content-Type": "application/json"})
    try:
        with urlopen(req, timeout=5) as response:
            reply = json.load(response)
            return response.status, (reply["result"]["status"], reply.get("id"))
    except HTTPError as error:
        return error.code, error.read()


oracle_url, go_url = sys.argv[1:]
for name, payload, expected_status, expected_id in [
    ("ping", b'{"method":"ping"}', 200, None),
    ("escaped Unicode ID", br'{"method":"ping","params":[{"id":"\u0041\u03A9\uD83D\uDE00"}]}', 200, "AΩ😀"),
    ("case-sensitive method", b'{"METHOD":"ping"}', 400, None),
    ("first document", b'{"method":"ping"} {"method":"unknown"}', 200, None),
    ("comment", b'/* comment */ {"method":"ping"}', 200, None),
    ("duplicate key", b'{"method":"ping","method":"ping"}', 400, None),
    ("nested duplicate key", b'{"method":"ping","params":[{"x":1,"x":2}]}', 400, None),
    ("incomplete object", b'{', 400, None),
    ("multiline missing colon", b'{\n "method" "ping"\n}', 400, None),
]:
    oracle = request(oracle_url, payload)
    actual = request(go_url, payload)
    if (
        oracle[0] != expected_status
        or (expected_status == 200 and oracle[1] != ("success", expected_id))
        or actual != oracle
    ):
        sys.exit(f"{name}: rippled returned {oracle!r}, goXRPL returned {actual!r}")
    print(f"RPC reader matched for {name} (HTTP {actual[0]})")
