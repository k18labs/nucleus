#!/usr/bin/env python3
"""Fixed-rate authorized REST load against a provisioned nucleus project."""
import argparse
import concurrent.futures
import json
import math
import os
import queue
import ipaddress
import ssl
import sys
import threading
import time
import urllib.error
import urllib.request

RESPONSE_DIAGNOSTIC_BYTES = 256
RESPONSE_READ_CHUNK_BYTES = 16 * 1024
MAX_REQUESTS_PER_PHASE = 300_000


def validate_origin(url):
    from urllib.parse import urlsplit

    try:
        parsed = urlsplit(url)
        hostname = parsed.hostname
        port = parsed.port
    except ValueError as error:
        raise ValueError("URL must be a valid absolute HTTP(S) origin") from error
    if parsed.scheme not in {"http", "https"} or not hostname or parsed.username or parsed.password:
        raise ValueError("URL must be an absolute HTTP(S) origin without embedded credentials")
    if parsed.query or parsed.fragment:
        raise ValueError("URL must not include a query or fragment")
    if parsed.scheme == "http":
        try:
            loopback = ipaddress.ip_address(hostname).is_loopback
        except ValueError:
            loopback = hostname.lower() == "localhost"
        if not loopback:
            raise ValueError("cleartext HTTP is allowed only for localhost loopback testing")
    if port is not None and not 1 <= port <= 65535:
        raise ValueError("URL port is outside the valid range")


def read_response(response):
    """Drain a response without retaining an unbounded payload."""
    prefix = bytearray()
    while True:
        chunk = response.read(RESPONSE_READ_CHUNK_BYTES)
        if not chunk:
            break
        remaining = RESPONSE_DIAGNOSTIC_BYTES - len(prefix)
        if remaining > 0:
            prefix.extend(chunk[:remaining])
    return bytes(prefix)


def request(url, method="GET", token=None, body=None, etag=None, opener=None):
    data = None if body is None else json.dumps(body, separators=(",", ":")).encode()
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    if etag:
        headers["If-Match"] = etag
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    started = time.perf_counter()
    try:
        response_context = urllib.request.urlopen(req, timeout=30) if opener is None else opener.open(req, timeout=30)
        with response_context as response:
            payload = read_response(response)
            return (time.perf_counter() - started) * 1000, response.status, payload
    except urllib.error.HTTPError as error:
        try:
            return (time.perf_counter() - started) * 1000, error.code, read_response(error)
        finally:
            error.close()


def percentile(values, fraction):
    ordered = sorted(values)
    return ordered[max(0, math.ceil(fraction * len(ordered)) - 1)]


def validate_phase_args(args, records, operation):
    validate_origin(args.url)
    if operation not in {"read", "write"}:
        raise ValueError("operation must be read or write")
    if not 1 <= args.seconds <= 300 or not 1 <= args.rps <= 10000 or not 1 <= args.workers <= 256:
        raise ValueError("seconds, rps, or workers exceed supported bounds")
    total = args.seconds * args.rps
    if total > MAX_REQUESTS_PER_PHASE:
        raise ValueError(f"a phase may schedule at most {MAX_REQUESTS_PER_PHASE} requests")
    if not records or any(not isinstance(record, str) or not record.strip() for record in records):
        raise ValueError("record IDs must be non-empty strings")
    if len(records) != len(set(records)):
        raise ValueError("record IDs must be unique")
    if operation == "write" and len(records) < total:
        raise ValueError(f"write phase requires at least {total} unique records")


def run_phase(args, token, records, operation, opener=None):
    validate_phase_args(args, records, operation)
    total = args.rps * args.seconds
    jobs = queue.Queue(maxsize=args.workers * 2)
    latencies = []
    failure_count = 0
    failure_status_counts = {}
    failure_samples = []
    completed_count = 0
    lock = threading.Lock()
    body = {"data": {"text": "x" * 1024}}

    def worker():
        nonlocal completed_count, failure_count
        while True:
            item = jobs.get()
            if item is None:
                jobs.task_done()
                return
            slot, scheduled = item
            record = records[slot] if operation == "write" else records[slot % len(records)]
            url = f"{args.url.rstrip('/')}/v1/projects/{args.project}/collections/{args.collection}/records/{record}"
            method = "GET" if operation == "read" else "PATCH"
            etag = None if operation == "read" else '"1"'
            try:
                _, status, response_body = request(url, method, token, None if operation == "read" else body, etag, opener)
            except Exception:
                status = 0
                response_body = b""
            completed = time.perf_counter()
            with lock:
                completed_count += 1
                if status == 200:
                    latencies.append((completed - scheduled) * 1000)
                else:
                    failure_count += 1
                    code = str(status)
                    failure_status_counts[code] = failure_status_counts.get(code, 0) + 1
                    if len(failure_samples) < 5:
                        failure_samples.append({"slot": slot, "status": status, "body": response_body})
            jobs.task_done()

    start = time.perf_counter()
    with concurrent.futures.ThreadPoolExecutor(max_workers=args.workers) as pool:
        for _ in range(args.workers):
            pool.submit(worker)
        for slot in range(total):
            scheduled = start + slot / args.rps
            delay = scheduled - time.perf_counter()
            if delay > 0:
                time.sleep(delay)
            jobs.put((slot, scheduled))
        enqueue_end = time.perf_counter()
        for _ in range(args.workers):
            jobs.put(None)
        jobs.join()
    wall = time.perf_counter() - start
    formatted_failure_samples = []
    for item in failure_samples:
        sample = {"status": item["status"], "slot": item["slot"]}
        if item["status"] == 0:
            sample["message"] = "transport error"
        elif item["body"]:
            sample["body"] = item["body"][:256].decode("utf-8", "replace")
        formatted_failure_samples.append(sample)
    return {
        "operation": operation,
        "target_rps": args.rps,
        "requests": completed_count,
        "successes": len(latencies),
        "errors": failure_count,
        "omitted_slots": max(0, total - completed_count),
        "achieved_rps": completed_count / wall if wall else 0,
        "p50_ms": percentile(latencies, .50) if latencies else None,
        "p95_ms": percentile(latencies, .95) if latencies else None,
        "p99_ms": percentile(latencies, .99) if latencies else None,
        "max_ms": max(latencies) if latencies else None,
        "scheduler_duration_s": enqueue_end - start,
        "wall_duration_s": wall,
        "status_counts": failure_status_counts,
        "failure_samples": formatted_failure_samples,
    }


def evaluate_gate(result, operation):
    latency_target = 10.0 if operation == "read" else 25.0
    failures = []
    if result["errors"]:
        failures.append("request_errors")
    if result["omitted_slots"]:
        failures.append("omitted_slots")
    if result["achieved_rps"] < result["target_rps"] * .99:
        failures.append("offered_load_below_99_percent")
    if result["p95_ms"] is None or result["p95_ms"] > latency_target:
        failures.append("p95_over_target")
    result["p95_target_ms"] = latency_target
    result["gate"] = "pass" if not failures else "fail"
    result["gate_failures"] = failures
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True, help="base URL, including scheme")
    parser.add_argument("--ca-cert", help="CA certificate PEM file for a private/test HTTPS endpoint; verification stays enabled")
    parser.add_argument("--project", required=True)
    parser.add_argument("--email", required=True)
    parser.add_argument("--collection", required=True)
    parser.add_argument("--records", required=True, help="comma-separated record IDs")
    parser.add_argument("--seconds", type=int, default=10)
    parser.add_argument("--rps", type=int, default=100)
    parser.add_argument("--workers", type=int, default=10)
    parser.add_argument("--writes", action="store_true", help="measure updates; requires one unique version-1 row per request")
    args = parser.parse_args()
    try:
        validate_origin(args.url)
    except ValueError as error:
        parser.error(str(error))
    password = os.environ.get("NUCLEUS_PERF_PASSWORD", "")
    if not password:
        parser.error("set NUCLEUS_PERF_PASSWORD in the environment")
    records = [value.strip() for value in args.records.split(",") if value.strip()]
    required = args.rps * args.seconds if args.writes else 1
    if len(records) < required:
        parser.error(f"supply at least {required} records for this workload")
    try:
        validate_phase_args(args, records, "write" if args.writes else "read")
    except ValueError as error:
        parser.error(str(error))
    login_url = args.url.rstrip("/") + f"/v1/projects/{args.project}/auth/login"
    login_data = json.dumps({"email": args.email, "password": password}, separators=(",", ":")).encode()
    login_request = urllib.request.Request(login_url, data=login_data, headers={"Content-Type": "application/json"}, method="POST")
    opener = urllib.request
    if args.ca_cert:
        tls_context = ssl.create_default_context(cafile=args.ca_cert)
        opener = urllib.request.build_opener(urllib.request.HTTPSHandler(context=tls_context))
    login_started = time.perf_counter()
    try:
        with opener.open(login_request, timeout=30) as response:
            login_ms = (time.perf_counter() - login_started) * 1000
            payload = json.loads(response.read())
            token = payload["access_token"]
    except urllib.error.HTTPError as error:
        parser.error(f"login failed with HTTP {error.code}")
    except (KeyError, TypeError, ValueError, json.JSONDecodeError):
        parser.error("login response did not contain a valid access token")
    operation = "write" if args.writes else "read"
    result = evaluate_gate(run_phase(args, token, records, operation, opener), operation)
    result["login_ms_excluded"] = round(login_ms, 3)
    print(json.dumps(result, sort_keys=True))
    return int(result["gate"] != "pass")


if __name__ == "__main__":
    sys.exit(main())
