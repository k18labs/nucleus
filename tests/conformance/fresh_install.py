"""Run a new standalone installation through its public entry points (npm run test:fresh)."""
import concurrent.futures
import json
import os
import re
import secrets
import selectors
import socket
import subprocess
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]


def enroll(binary, config, password):
    args = [str(binary), "operator", "enroll", "--config", str(config),
            "--email", "first@example.test"]
    if os.name == "nt":
        from winpty import PtyProcess
        terminal = PtyProcess.spawn(args)
        reader, read = terminal.fileobj, lambda: terminal.read(4096)
        send = lambda: terminal.write(password + "\r")
        close = terminal.close
    else:
        import pty
        import termios
        master, slave = pty.openpty()
        child = subprocess.Popen(args, stdin=slave, stdout=slave, stderr=slave)
        reader, read = master, lambda: os.read(master, 4096).decode()
        def send():
            until = time.monotonic() + 5
            while termios.tcgetattr(slave)[3] & termios.ECHO:
                if time.monotonic() > until:
                    raise RuntimeError("CLI did not disable terminal echo")
                time.sleep(0.01)
            os.write(master, (password + "\r").encode())
        def close():
            child.terminate()
            child.wait(timeout=10)
            os.close(slave)
            os.close(master)
    seen = ""
    try:
        with selectors.DefaultSelector() as selector:
            selector.register(reader, selectors.EVENT_READ)
            for prompt in ["New account password: ", "Confirm new account password: ",
                           "operator enroll: ok."]:
                limit = time.monotonic() + 20
                while prompt not in seen:
                    if not selector.select(max(0, limit - time.monotonic())):
                        raise RuntimeError("Local enrollment did not reach " + prompt)
                    seen += read()
                    if password in seen:
                        raise RuntimeError("CLI echoed a password")
                seen = seen.split(prompt, 1)[1]
                if "password" in prompt:
                    # On ConPTY the program switches input mode just after printing the prompt.
                    if os.name == "nt":
                        time.sleep(0.08)
                    send()
    finally:
        close()


def main():
    with tempfile.TemporaryDirectory(prefix="nucleus-fresh-") as directory:
        work = Path(directory)
        binary = work / ("nucleus.exe" if os.name == "nt" else "nucleus")
        subprocess.run(["go", "build", "-o", binary, "./cmd/nucleus"], cwd=ROOT, check=True)
        config = work / "nucleus.toml"
        # Reserve the chosen public port through setup. gRPC chooses its own port at startup.
        with socket.socket() as reserved:
            reserved.bind(("127.0.0.1", 0))
            listen = f"127.0.0.1:{reserved.getsockname()[1]}"
            origin = "http://" + listen
            config.write_text(f'[server]\nlisten="{listen}"\ngrpc_listen="127.0.0.1:0"\npublic_url="{origin}"\n')
            initialized = subprocess.check_output([binary, "init", "--config", config], text=True)
            starter = re.search(r"Starter project ID \(unowned\): ([^\s]+)", initialized)[1]
            operator_password = secrets.token_urlsafe(30)
            user_password = secrets.token_urlsafe(30)
            enroll(binary, config, operator_password)
        with (work / "server.log").open("wb") as log:
            server = subprocess.Popen([binary, "serve", "--config", config], stdout=subprocess.PIPE,
                                      stderr=log, text=True)
            try:
                # Read the startup banner asynchronously so a bad
                # startup cannot hang the CI runner.
                with concurrent.futures.ThreadPoolExecutor(1) as pool:
                    ready = pool.submit(server.stdout.readline)
                    try:
                        line = ready.result(timeout=20)
                    except TimeoutError:
                        server.kill()
                        raise
                address = re.fullmatch(r"serve: listening on (\S+) \(gRPC (127\.0\.0\.1:\d+)\)\s*", line)
                if not address or address[1] != listen:
                    raise RuntimeError("Server did not announce the configured loopback endpoint")
                inputs = dict(origin=origin, starter=starter, operatorPassword=operator_password,
                              userPassword=user_password)
                result = subprocess.check_output(["node", "tests/conformance/fresh-browser.mjs"],
                                                 input=json.dumps(inputs), cwd=ROOT, timeout=240, text=True)
                ids = json.loads(result)
                env = dict(os.environ, NUCLEUS_FRESH_GRPC=address[2], NUCLEUS_FRESH_PASSWORD=user_password,
                           NUCLEUS_FRESH_PROJECT=starter, NUCLEUS_FRESH_COLLECTION=ids["collection"],
                           NUCLEUS_FRESH_RECORD=ids["record"])
                subprocess.run(["go", "test", "-count=1", "./tests/conformance", "-run",
                                "^TestFreshInstallGRPC$"], env=env, cwd=ROOT, check=True, timeout=100)
            finally:
                server.terminate()
                server.wait(timeout=10)
                server.stdout.close()
        print("Fresh CLI enrollment, starter adoption, invitation, console policy, REST, SDK and gRPC passed.")


if __name__ == "__main__":
    main()
