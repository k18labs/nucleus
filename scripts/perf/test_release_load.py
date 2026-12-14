import argparse
import importlib.util
import json
import os
import contextlib
import io
import ssl
import subprocess
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


SPEC = importlib.util.spec_from_file_location("release_load", Path(__file__).with_name("release_load.py"))
LOAD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(LOAD)


class Handler(BaseHTTPRequestHandler):
    count = 0
    lock = threading.Lock()

    def do_GET(self):
        with self.lock:
            type(self).count += 1
        payload = json.dumps({"data": {"text": "ok"}, "version": 1}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_PUT(self):
        payload = b"x" * (LOAD.RESPONSE_DIAGNOSTIC_BYTES + LOAD.RESPONSE_READ_CHUNK_BYTES * 2)
        self.send_response(200)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_DELETE(self):
        payload = b"e" * (LOAD.RESPONSE_DIAGNOSTIC_BYTES + LOAD.RESPONSE_READ_CHUNK_BYTES * 2)
        self.send_response(503)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_POST(self):
        with self.lock:
            type(self).count += 1
        body = b'{"error":"deliberately bounded test detail"}'
        self.send_response(403)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


class ReleaseLoadTest(unittest.TestCase):
    def test_origin_requires_tls_outside_loopback(self):
        for url in ("http://localhost:8080", "http://127.0.0.1:8080", "https://api.example.test"):
            with self.subTest(url=url):
                LOAD.validate_origin(url)
        for url in (
            "http://api.example.test", "ftp://localhost", "https://user:pass@example.test",
            "https://example.test/path?token=x", "https://example.test/path#fragment", "https://[::1",
        ):
            with self.subTest(url=url):
                with self.assertRaises(ValueError):
                    LOAD.validate_origin(url)

    def test_phase_validation_prevents_deadlocks_and_invalid_workloads(self):
        args = argparse.Namespace(url="http://127.0.0.1", project="p", collection="c", seconds=10, rps=100, workers=10)
        LOAD.validate_phase_args(args, ["record"], "read")
        def workload(**overrides):
            values = vars(args) | overrides
            return argparse.Namespace(**values)
        invalid = [
            (workload(workers=0), ["record"], "read"),
            (args, ["record"], "scan"),
            (args, ["record", "record"], "read"),
            (workload(seconds=300, rps=1001), ["record"], "read"),
            (args, ["record"], "write"),
        ]
        for workload, records, operation in invalid:
            with self.subTest(workers=workload.workers, operation=operation, records=len(records)):
                with self.assertRaises(ValueError):
                    LOAD.validate_phase_args(workload, records, operation)

    def test_request_limit_bounds_exact_percentile_samples(self):
        args = argparse.Namespace(seconds=10, rps=100, workers=10)
        self.assertLessEqual(args.seconds * args.rps, LOAD.MAX_REQUESTS_PER_PHASE)
        self.assertEqual(LOAD.MAX_REQUESTS_PER_PHASE, 300_000)

        argv = [
            "release_load.py", "--url", "http://127.0.0.1", "--project", "p",
            "--email", "user@example.test", "--collection", "c", "--records", "r",
            "--seconds", "300", "--rps", "1001",
        ]
        old_argv = __import__("sys").argv
        old_password = os.environ.get("NUCLEUS_PERF_PASSWORD")
        __import__("sys").argv = argv
        os.environ["NUCLEUS_PERF_PASSWORD"] = "not-used"
        try:
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as raised:
                LOAD.main()
        finally:
            __import__("sys").argv = old_argv
            if old_password is None:
                os.environ.pop("NUCLEUS_PERF_PASSWORD", None)
            else:
                os.environ["NUCLEUS_PERF_PASSWORD"] = old_password
        self.assertEqual(raised.exception.code, 2)

    def test_percentiles_use_nearest_rank(self):
        values = [9, 1, 5, 3, 7]
        self.assertEqual(LOAD.percentile(values, .50), 5)
        self.assertEqual(LOAD.percentile(values, .95), 9)
        self.assertEqual(LOAD.percentile(values, .99), 9)

    def test_gate_evaluates_latency_and_offered_rate_separately(self):
        baseline = {"errors": 0, "omitted_slots": 0, "achieved_rps": 100, "target_rps": 100, "p95_ms": 9.9}
        self.assertEqual(LOAD.evaluate_gate(baseline.copy(), "read")["gate"], "pass")
        slow = baseline | {"p95_ms": 10.1}
        self.assertIn("p95_over_target", LOAD.evaluate_gate(slow, "read")["gate_failures"])
        under_rate = baseline | {"achieved_rps": 98.9}
        self.assertIn("offered_load_below_99_percent", LOAD.evaluate_gate(under_rate, "read")["gate_failures"])
        write = baseline | {"p95_ms": 24.9}
        self.assertEqual(LOAD.evaluate_gate(write, "write")["gate"], "pass")

    def test_fixed_rate_counts_successful_public_requests(self):
        Handler.count = 0
        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            args = argparse.Namespace(url=f"http://127.0.0.1:{server.server_port}", project="p", collection="c", rps=20, seconds=1, workers=4)
            result = LOAD.run_phase(args, "test", ["record"], "read")
            self.assertEqual(result["requests"], 20)
            self.assertEqual(result["successes"], 20)
            self.assertEqual(result["errors"], 0)
            self.assertEqual(result["omitted_slots"], 0)
            self.assertEqual(Handler.count, 20)
            self.assertGreaterEqual(result["p50_ms"], 0)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    def test_http_error_body_is_returned_for_bounded_diagnostics(self):
        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            _, status, body = LOAD.request(f"http://127.0.0.1:{server.server_port}/", method="POST")
            self.assertEqual(status, 403)
            self.assertIn(b"deliberately bounded", body)
            item = {"slot": 2, "status": status, "body": body}
            sample = {"status": item["status"], "slot": item["slot"], "body": item["body"][:256].decode("utf-8", "replace")}
            self.assertLessEqual(len(sample["body"].encode()), 256)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    def test_http_error_drains_large_response_with_bounded_prefix(self):
        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            _, status, body = LOAD.request(f"http://127.0.0.1:{server.server_port}/", method="DELETE")
            self.assertEqual(status, 503)
            self.assertEqual(len(body), LOAD.RESPONSE_DIAGNOSTIC_BYTES)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    def test_request_drains_large_response_and_retains_only_diagnostic_prefix(self):
        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            _, status, body = LOAD.request(f"http://127.0.0.1:{server.server_port}/", method="PUT")
            self.assertEqual(status, 200)
            self.assertEqual(len(body), LOAD.RESPONSE_DIAGNOSTIC_BYTES)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    def test_failed_load_retains_only_five_bounded_samples(self):
        class Args:
            url = "http://127.0.0.1"
            project = "p"
            collection = "c"
            rps = 10
            seconds = 1
            workers = 2

        def failed_request(*_args, **_kwargs):
            return 1.0, 503, b"x" * (LOAD.RESPONSE_DIAGNOSTIC_BYTES * 10)

        original = LOAD.request
        LOAD.request = failed_request
        try:
            result = LOAD.run_phase(Args(), "token", ["record"], "read")
        finally:
            LOAD.request = original
        self.assertEqual(result["errors"], 10)
        self.assertEqual(result["status_counts"], {"503": 10})
        self.assertEqual(len(result["failure_samples"]), 5)
        self.assertTrue(all(len(item["body"].encode()) <= LOAD.RESPONSE_DIAGNOSTIC_BYTES for item in result["failure_samples"]))

    def test_private_ca_is_verified_and_trusted(self):
        with tempfile.TemporaryDirectory() as directory:
            key = os.path.join(directory, "key.pem")
            cert = os.path.join(directory, "cert.pem")
            certgen = os.path.join(directory, "certgen.go")
            with open(certgen, "w", encoding="utf-8") as source:
                source.write('''package main
import (
  "crypto/rand"
  "crypto/rsa"
  "crypto/x509"
  "crypto/x509/pkix"
  "encoding/pem"
  "math/big"
  "os"
  "time"
)
func main() {
  key, err := rsa.GenerateKey(rand.Reader, 2048); if err != nil { panic(err) }
  tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName:"localhost"}, DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA:true, BasicConstraintsValid:true}
  der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key); if err != nil { panic(err) }
  cert, _ := os.Create(os.Args[1]); _ = pem.Encode(cert, &pem.Block{Type:"CERTIFICATE", Bytes:der}); _ = cert.Close()
  keyFile, _ := os.Create(os.Args[2]); _ = pem.Encode(keyFile, &pem.Block{Type:"RSA PRIVATE KEY", Bytes:x509.MarshalPKCS1PrivateKey(key)}); _ = keyFile.Close()
}
'''.replace('"math/big"', '"math/big"\n  "net"'))
            subprocess.run(["go", "run", certgen, cert, key], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

            class TLSHandler(Handler):
                pass

            server = ThreadingHTTPServer(("127.0.0.1", 0), TLSHandler)
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            context.load_cert_chain(cert, key)
            server.socket = context.wrap_socket(server.socket, server_side=True)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                url = f"https://localhost:{server.server_port}/"
                trusted = ssl.create_default_context(cafile=cert)
                opener = __import__("urllib.request", fromlist=["build_opener"]).build_opener(
                    __import__("urllib.request", fromlist=["HTTPSHandler"]).HTTPSHandler(context=trusted)
                )
                _, status, _ = LOAD.request(url, opener=opener)
                self.assertEqual(status, 200)
                with self.assertRaises(Exception) as failure:
                    LOAD.request(url)
                self.assertIsInstance(failure.exception.reason, ssl.SSLCertVerificationError)
            finally:
                server.shutdown()
                server.server_close()
                thread.join()


if __name__ == "__main__":
    unittest.main()
