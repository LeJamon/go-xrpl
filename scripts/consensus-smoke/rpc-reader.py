"""Compare how the two running nodes dispatch and diagnose HTTP RPC documents."""

import json
import sys
from urllib.error import HTTPError
from urllib.request import Request, urlopen


def request(url, body):
    req = Request(url, data=body, headers={"Content-Type": "application/json"})
    try:
        with urlopen(req, timeout=5) as response:
            return response.status, json.load(response)["result"]["status"]
    except HTTPError as error:
        return error.code, error.read()


oracle_url, go_url = sys.argv[1:]
for name, payload, expected_status in [
    ("ping", b'{"method":"ping"}', 200),
    ("case-sensitive method", b'{"METHOD":"ping"}', 400),
    ("first document", b'{"method":"ping"} {"method":"unknown"}', 200),
    ("comment", b'/* comment */ {"method":"ping"}', 200),
    ("duplicate key", b'{"method":"ping","method":"ping"}', 400),
    ("nested duplicate key", b'{"method":"ping","params":[{"x":1,"x":2}]}', 400),
    ("incomplete object", b'{', 400),
    ("multiline missing colon", b'{\n "method" "ping"\n}', 400),
]:
    oracle = request(oracle_url, payload)
    actual = request(go_url, payload)
    if (
        oracle[0] != expected_status
        or (expected_status == 200 and oracle[1] != "success")
        or actual != oracle
    ):
        sys.exit(f"{name}: rippled returned {oracle!r}, goXRPL returned {actual!r}")
    print(f"RPC reader matched for {name} (HTTP {actual[0]})")
