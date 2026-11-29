#!/usr/bin/env python3
"""Generates the cluster secrets: CA, certificate, keys and the initial user.

By default it builds and runs cmd/admin inside a Go container, so only Docker
is required; --native uses the locally installed Go. The password is never
printed: it is stored in <folder>/credentials.txt, readable only by the owner.
"""
import argparse
import os
from pathlib import Path
import shutil
import subprocess
import sys

DEFAULT_HOSTS = "localhost,127.0.0.1,cn1,cn2,cn3,dn1,dn2,dn3,dn4"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--native", action="store_true", help="run go run locally")
    parser.add_argument("--go", default=os.environ.get("GO_BINARY", "go"), help="Go executable for --native")
    parser.add_argument("--out", default=".secrets", help="output folder, relative to the repository (default .secrets)")
    parser.add_argument("--hosts", default="", help="additional IPs or hostnames for the certificate, comma-separated (AWS)")
    parser.add_argument("--user", default="demo", help="initial user, or user to add")
    parser.add_argument("--add-user", action="store_true", help="add a user without regenerating keys")
    parser.add_argument("--password-file", help="private file with a 12-72 byte password; random if omitted")
    args = parser.parse_args()
    root = Path(__file__).resolve().parent.parent
    administrator = ["go", "run", "./cmd/admin", "--out", args.out, "--hosts", DEFAULT_HOSTS + ("," + args.hosts if args.hosts else ""), "--user", args.user]
    if args.add_user:
        administrator.append("--add-user")
    password_path = None
    if args.password_file:
        password_path = Path(args.password_file).expanduser().resolve()
        if not password_path.is_file():
            parser.error("--password-file must point to an existing file")
    if args.native:
        if not shutil.which(args.go):
            parser.error("Go is not available; install Go >= 1.25 or use Docker mode")
        administrator[0] = args.go
        if password_path:
            administrator.extend(["--password-file", str(password_path)])
        command = administrator
    else:
        if not shutil.which("docker"):
            parser.error("Docker is not available; install Docker Desktop/Engine or use --native")
        command = ["docker", "run", "--rm", "-v", str(root) + ":/src", "-w", "/src"]
        # Avoids creating root-owned files on a Linux workstation.
        if hasattr(os, "getuid"):
            command.extend(["--user", f"{os.getuid()}:{os.getgid()}", "-e", "GOCACHE=/tmp/go-build", "-e", "GOPATH=/tmp/go"])
        if password_path:
            command.extend(["-v", str(password_path) + ":/run/password:ro"])
            administrator.extend(["--password-file", "/run/password"])
        command.extend(["golang:1.26-alpine"] + administrator)
    try:
        subprocess.run(command, cwd=root, check=True)
    except (OSError, subprocess.CalledProcessError) as error:
        print(f"Setup failed: {error}", file=sys.stderr)
        return 1
    print(f"Done. The initial password is in {args.out}/credentials.txt.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
