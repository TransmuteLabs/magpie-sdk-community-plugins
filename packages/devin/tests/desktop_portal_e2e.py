"""Exercise the local Desktop portal through a real Magpie native gateway."""

import argparse
from contextlib import ExitStack
import http.client
import json
from pathlib import Path
import socket
import subprocess
import tempfile
import time

from conformance import data_frame, fields, text_field
from http_e2e import (
    CALLER_KEY, LIMIT, MODEL, SERVICE, DenyProxy, Gateway, Provider,
    assert_provider_credentials, emitted_text, prompt, require, server_thread, terminal,
)


PORTAL_KEY = "local-desktop-credential-for-fixture"
LOGIN_CODE = "ott$" + "13" * 32
PREFIX = "/_route/api_server"
SEAT = "/exa.seat_management_pb.SeatManagementService/"


def connect(port, path, body=None, *, stream=False, method="POST", headers=None):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
    try:
        connection.request(method, path, body, {
            "Content-Type": "application/connect+proto" if stream else "application/proto",
            "Connect-Protocol-Version": "1",
            **(headers or {}),
        })
        transport = connection.sock
        return connection, connection.getresponse(), transport
    except BaseException:
        connection.close()
        raise


def request(port, path, body=None, **options):
    connection, response, _ = connect(port, path, body, **options)
    try:
        payload = response.read(LIMIT + 1)
        require(len(payload) <= LIMIT, "portal response exceeded the fixture bound")
        return response.status, payload
    finally:
        response.close()
        connection.close()


def stop_portal(process):
    if process.poll() is None:
        process.terminate()
    try:
        status = process.wait(timeout=7)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=5)
        raise
    require(status == 0, "portal did not stop cleanly")


def start_portal(stack, executable, gateway, *, resume_port=None):
    port, web_port = resume_port, None
    if port is None:
        with socket.socket() as probe, socket.socket() as web_probe:
            probe.bind(("127.0.0.1", 0))
            web_probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
            web_port = web_probe.getsockname()[1]
    log_name = "portal.log" if resume_port is None else "portal-restart.log"
    log = stack.enter_context((gateway.artifacts / log_name).open("w"))
    command = [
        str(executable), "--listen", f"127.0.0.1:{port}",
        "--gateway", f"http://127.0.0.1:{gateway.port}",
    ]
    env = {
        **gateway.env, "MAGPIE_DEVIN_DESKTOP_KEY": PORTAL_KEY, "MAGPIE_GATEWAY_KEY": CALLER_KEY,
    }
    env.pop("MAGPIE_DEVIN_DESKTOP_LOGIN_CODE", None)
    if web_port is not None:
        command += ["--web-listen", f"127.0.0.1:{web_port}"]
        env["MAGPIE_DEVIN_DESKTOP_LOGIN_CODE"] = LOGIN_CODE
    process = subprocess.Popen(command, cwd=gateway.home, env=env, stdout=log, stderr=subprocess.STDOUT)
    stack.callback(stop_portal, process)
    end = time.monotonic() + 10
    while time.monotonic() < end:
        require(process.poll() is None, "portal exited at startup")
        try:
            if all(request(listener, "/api/healthz", method="GET") == (200, b'"OK"\n')
                   for listener in (port, web_port) if listener is not None):
                return port, web_port
        except OSError:
            pass
        time.sleep(0.05)
    raise AssertionError("portal did not become ready")


def enroll(port, web_port):
    for path in ("/auth/windsurf/continue", "/auth/windsurf/show-auth-code", "/devin/account/login"):
        status, payload = request(web_port, path + "?state=fixture", method="GET")
        require(status == 200 and b"Provide Devin auth token" in payload,
                "local browser sign-in help was unavailable")
        require(all(value.encode() not in payload for value in (LOGIN_CODE, PORTAL_KEY, CALLER_KEY)),
                "browser help contained a credential")
    register = SEAT + "RegisterUser"
    require(request(web_port, register, method="GET")[0] == 404,
            "web listener exposed local registration")
    require(request(port, register, text_field(1, "ott$" + "ff" * 32))[0] == 401,
            "unknown enrollment code was accepted")
    body = text_field(1, LOGIN_CODE)
    status, payload = request(port, register, body)
    require(status == 200 and fields(payload) == {
        1: [PORTAL_KEY.encode()], 2: [b"Magpie Local"], 3: [f"http://127.0.0.1:{port}".encode()],
    }, "registration response did not match the Desktop contract")
    require(request(port, register, body)[0] == 401, "registration code could be replayed")
    return fields(payload)[1][0].decode()


def chat(metadata, *prompts):
    return data_frame(metadata + text_field(21, MODEL) + b"".join(text_field(3, part) for part in prompts))


def check_account_catalog(port, metadata, provider):
    status, payload = request(port, PREFIX + SEAT + "GetUserStatus", metadata)
    require(status == 200, "local status unavailable")
    user, outer_plan = fields(payload)[1][0], fields(payload)[2][0]
    plan = fields(fields(fields(user)[13][0])[1][0])
    require(plan == fields(outer_plan) and plan.get(2) == [b"Magpie Local"]
            and 33 not in plan and 34 not in plan, "local status advertised cloud capabilities")
    catalog, = fields(user)[33]
    model, = fields(catalog)[1]
    sort, = fields(catalog)[2]
    group, = fields(sort)[2]
    require(fields(model)[22] == [MODEL.encode()] and fields(group)[2] == fields(model)[1],
            "Desktop's account catalog did not preserve the scoped model and picker label")
    require(not provider.snapshot(), "Desktop's account catalog dispatched a chat")
    return payload


def check_local_portal(port, gateway, provider, key):
    metadata = text_field(1, text_field(3, key))

    for surface, team_field in (("Cli", 3), ("Command", 2), ("Cascade", 7)):
        name = "Get" + surface + "ModelConfigs"
        for site in (False, True):
            path = PREFIX + SERVICE + name + ("ForSite" if site else "")
            headers = {"Authorization": "Bearer " + key} if site else None
            status, payload = request(port, path, b"" if site else metadata, headers=headers)
            require(status == 200, f"{path} unavailable")
            require([fields(row).get(22, [b""])[0].decode() for row in fields(payload)[1]] == [MODEL],
                    f"{path} did not preserve the Magpie caller's model restriction")
            if site:
                status, _ = request(port, path, text_field(team_field, "fixture-foreign-team"), headers=headers)
                require(status == 400, f"{path} accepted an unsupported team scope")
    require(request(port, PREFIX + SERVICE + "GetModelStatuses", metadata) == (200, b""),
            "advisory model statuses fabricated availability")

    path = PREFIX + SERVICE + "GetChatMessage"
    paired = chat(metadata, prompt(1, "paired-must-refuse"))
    status, _, payload = gateway.request(SERVICE + "GetChatMessage", paired)
    require(status == 200 and not terminal(payload, "aborted") and not provider.snapshot(),
            "ordinary paired ingress dispatched without its original executor")
    first = prompt(1, "desktop-portal-text")
    status, payload = request(port, path, chat(metadata, first), stream=True)
    require(status == 200, "Connect turn failed")
    messages = terminal(payload)
    require(emitted_text(messages) == b"http-roundtrip" and any(7 in message for message in messages),
            "Magpie reply or Usage did not reach Desktop")

    next_turn = chat(metadata, first, prompt(2, "http-roundtrip"), prompt(1, "desktop-portal-resume"))
    status, payload = request(port, path, next_turn, stream=True)
    require(status == 200 and emitted_text(terminal(payload)) == b"http-roundtrip",
            "client-owned history did not complete a second turn")
    resumed = provider.snapshot()[-1]["body"]["messages"]
    require([(part["role"], part["content"]) for part in resumed] == [
        ("user", "desktop-portal-text"), ("assistant", "http-roundtrip"), ("user", "desktop-portal-resume"),
    ], "client-owned conversation changed on the provider wire")

    baseline = len(provider.snapshot())
    for path, method in [("/api/acp/live", "GET"), ("/v1/sessions", "POST"),
                         (PREFIX + SEAT + "GetSelfDevinSessionToken", "POST"),
                         (SEAT + "ExchangeDevinCode", "POST")]:
        require(request(port, path, metadata, method=method)[0] == 404, "cloud operation was not refused")
    require(len(provider.snapshot()) == baseline == 2, "a cloud or duplicate turn reached the provider")

    connection, response, transport = connect(port, PREFIX + SERVICE + "GetChatMessage",
                                              chat(metadata, prompt(1, "e2e-disconnect")), stream=True)
    try:
        require(response.status == 200 and len(response.read(5)) == 5,
                "cancellation fixture did not get a Connect data frame")
        require(provider.blocked["disconnect"].wait(5), "provider did not enter the live turn")
        require(transport is not None, "portal closed the stream prematurely")
        transport.shutdown(socket.SHUT_RDWR)
    finally:
        response.close()
        connection.close()
    require(provider.cancelled["disconnect"].wait(5), "Desktop disconnect did not cancel Magpie's request")
    records = provider.snapshot()
    assert_provider_credentials(records)
    require(len(records) == 3 and all(value not in json.dumps(records) for value in (PORTAL_KEY, LOGIN_CODE)),
            "local credentials escaped to the provider")
    require(not provider.failures, "synthetic provider failed: " + str(provider.failures))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("magpie", "distribution", "portal", "artifacts"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--host-commit", required=True)
    args = parser.parse_args()
    artifacts = args.artifacts.resolve()
    artifacts.mkdir(parents=True, exist_ok=True)
    with ExitStack() as stack:
        home = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix="devin-local-portal-")))
        provider = server_thread(stack, Provider())
        proxy = server_thread(stack, DenyProxy())
        gateway = Gateway(args.magpie.resolve(), args.distribution.resolve(), home, artifacts,
                          f"http://127.0.0.1:{proxy.server_port}")
        stack.callback(gateway.close)
        gateway.configure(f"http://127.0.0.1:{provider.server_port}", expected_commit=args.host_commit)
        gateway.start()
        with ExitStack() as first:
            port, web_port = start_portal(first, args.portal.resolve(), gateway)
            key = enroll(port, web_port)
            metadata = text_field(1, text_field(3, key))
            first_status = check_account_catalog(port, metadata, provider)
        start_portal(stack, args.portal.resolve(), gateway, resume_port=port)
        require(request(port, SEAT + "RegisterUser", text_field(1, LOGIN_CODE))[0] == 404,
                "portal re-enabled registration on restart")
        require(check_account_catalog(port, metadata, provider) == first_status,
                "Desktop status changed on restart with the same keys")
        check_local_portal(port, gateway, provider, key)
        require(not proxy.requests, "fixture attempted nonlocal traffic")
    print(json.dumps({"host": args.host_commit, "local_registration_and_replay_guard": True,
                      "account_catalog_survives_portal_restart": True,
                      "local_catalog_stream_and_client_history": True, "provider_posts": 3,
                      "disconnect_observed": True, "cloud_requests_forwarded": 0,
                      "external_proxy_requests": 0, "fixture_stopped": True}))


if __name__ == "__main__":
    main()
