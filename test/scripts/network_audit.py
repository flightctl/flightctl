#!/usr/bin/env python3
"""Record which hosts a CI job connects to outside its runner.

Shows which external services a job still depends on. All traffic of the
containers, kind nodes and VMs leaves through the runner's uplink, so one
capture there sees everything. It only records the start of connections and DNS
answers, and never blocks anything.

Usage: network_audit.py start <dir>          start recording
       network_audit.py phase <dir> <name>   connections from now on belong to <name>
       network_audit.py report <dir>         stop, and print a Markdown table

Hosts that the CI runner itself needs are left out. The hosts of a connection
come from the TLS handshake, or else from the last DNS answer with its address.
Not recorded: UDP other than DNS, IPv6 and connections made before the start.
"""

import collections
import fnmatch
import ipaddress
import json
import pathlib
import re
import struct
import subprocess
import sys
import time

# Used by the GitHub Actions runner and its Azure host, not by the job.
CI_HOSTS = (
    "api.github.com",
    "*.actions.githubusercontent.com",
    "*.blob.core.windows.net",
    "168.63.129.16",
    "169.254.169.254",
)

SYN = "tcp[tcpflags] & (tcp-syn|tcp-ack) == tcp-syn"
TLS = "tcp[12] >> 4 << 2"
CLIENT_HELLO = f"(tcp[{TLS}] = 0x16 and tcp[({TLS}) + 5] = 0x01)"
CAPTURE_FILTER = f"udp port 53 or ({SYN}) or {CLIENT_HELLO}"


def uplink():
    route = subprocess.run(["ip", "-json", "route", "show", "default"], check=True, capture_output=True, text=True)
    return json.loads(route.stdout)[0]["dev"]


def start(directory):
    directory.mkdir(parents=True, exist_ok=True)
    phase(directory, "setup")
    log = (directory / "tcpdump.log").open("wb")
    # AppArmor only lets tcpdump write files that end in .pcap.
    process = subprocess.Popen(
        ["sudo", "-n", "tcpdump", "-i", uplink(), "-n", "-U", "-s", "2048", "-Z", "root", "-w", str(directory / "audit.pcap"), CAPTURE_FILTER],
        stdin=subprocess.DEVNULL, stdout=log, stderr=log, start_new_session=True,
    )
    for _ in range(50):
        if b"listening on" in (directory / "tcpdump.log").read_bytes():
            return
        if process.poll() is not None:
            break
        time.sleep(0.1)
    raise RuntimeError("tcpdump did not start: " + (directory / "tcpdump.log").read_text())


def phase(directory, name):
    with (directory / "phases").open("a") as phases:
        phases.write(f"{time.time()} {name}\n")


def packets(data):
    """Yield (time, source, destination, protocol, payload) of the IPv4 packets in a pcap file."""
    if data[:4] != b"\xd4\xc3\xb2\xa1" or struct.unpack_from("<I", data, 20)[0] != 1:
        raise ValueError("not a little-endian Ethernet pcap file")
    offset = 24
    while offset + 16 <= len(data):
        seconds, micros, size = struct.unpack_from("<III", data, offset)
        frame = data[offset + 16 : offset + 16 + size]
        offset += 16 + size
        if len(frame) < 34 or frame[12:14] != b"\x08\x00":
            continue
        ip = frame[14:]
        yield seconds + micros / 1e6, str(ipaddress.ip_address(ip[12:16])), str(ipaddress.ip_address(ip[16:20])), ip[9], ip[(ip[0] & 15) * 4 :]


def dns_name(message, offset):
    """Return the name at offset, and the offset after it."""
    labels, end = [], None
    for _ in range(128):
        length = message[offset]
        if length >= 0xC0:
            end = end or offset + 2
            offset = struct.unpack_from(">H", message, offset)[0] & 0x3FFF
        elif length == 0:
            return ".".join(labels).lower(), end or offset + 1
        else:
            labels.append(message[offset + 1 : offset + 1 + length].decode("ascii", "replace"))
            offset += 1 + length
    raise ValueError("DNS name does not end")


def dns_answer(message):
    """Return the name that a DNS response is about, and its IPv4 addresses."""
    questions, answers = struct.unpack_from(">HH", message, 4)
    if questions != 1:
        raise ValueError("not a normal DNS message")
    name, offset = dns_name(message, 12)
    offset += 4
    addresses = []
    for _ in range(answers):
        _, offset = dns_name(message, offset)
        kind, _, _, size = struct.unpack_from(">HHIH", message, offset)
        offset += 10
        if kind == 1:
            addresses.append(str(ipaddress.ip_address(message[offset : offset + 4])))
        offset += size
    return name, addresses


def server_name(hello):
    """Return the host in a TLS ClientHello, or None."""
    offset = 43
    offset += 1 + hello[offset]
    offset += 2 + struct.unpack_from(">H", hello, offset)[0]
    offset += 1 + hello[offset]
    offset += 2
    while offset + 4 <= len(hello):
        kind, size = struct.unpack_from(">HH", hello, offset)
        if kind == 0:
            length = struct.unpack_from(">H", hello, offset + 7)[0]
            return hello[offset + 9 : offset + 9 + length].decode("ascii", "replace").lower()
        offset += 4 + size
    return None


def analyze(data, phases):
    """Return {(host, port): {phase: connections}} and {looked up name without a connection: phase}."""
    names, flows, lookups = {}, {}, {}

    def phase_at(when):
        return next((name for begin, name in reversed(phases) if begin <= when), phases[0][1])

    for when, source, destination, protocol, segment in packets(data):
        source_port, destination_port = struct.unpack_from(">HH", segment)
        try:
            if protocol == 17 and source_port == 53:
                name, addresses = dns_answer(segment[8:])
                lookups.setdefault(name, phase_at(when))
                names.update(dict.fromkeys(addresses, name))
            elif protocol == 6:
                flow = (source, source_port, destination, destination_port)
                if segment[13] & 0x12 == 0x02:
                    flows[flow] = [names.get(destination, destination), phase_at(when)]
                elif flow in flows:
                    flows[flow][0] = server_name(segment[(segment[12] >> 4) * 4 :]) or flows[flow][0]
        except (IndexError, ValueError, struct.error):
            continue  # Truncated or not what the port suggests. The connection is still listed.

    hosts = collections.defaultdict(collections.Counter)
    for (_, _, _, port), (host, name) in flows.items():
        hosts[host, port][name] += 1
    connected = {host for host, _ in hosts}
    return hosts, {name: when for name, when in lookups.items() if name not in connected}


def is_ci(host):
    return any(fnmatch.fnmatch(host, pattern) for pattern in CI_HOSTS)


def markdown(hosts, lookups, phases):
    columns = list(dict.fromkeys(name for _, name in phases))
    lines = ["### Connections to external hosts", "", f"| Host | {' | '.join(columns)} |", "| --- |" + " ---: |" * len(columns)]
    for (host, port), counts in sorted(hosts.items()):
        if not is_ci(host):
            lines.append(f"| `{host}:{port}` | " + " | ".join(str(counts[column] or "") for column in columns) + " |")
    # Names that a search domain was added to are noise from container resolvers.
    names = sorted(name for name in lookups if "." in name and not is_ci(name) and not re.search(r"\.(internal\.cloudapp\.net|in-addr\.arpa|cluster\.local|local)$", name))
    if names:
        lines += ["", "Looked up, but not connected to: " + ", ".join(f"`{name}` ({lookups[name]})" for name in names)]
    return "\n".join(lines)


def report(directory):
    capture = directory / "audit.pcap"
    subprocess.run(["sudo", "-n", "pkill", "-INT", "-f", f"tcpdump .*{capture}"], check=False)
    time.sleep(1)
    data = subprocess.run(["sudo", "-n", "cat", str(capture)], check=True, capture_output=True).stdout
    phases = [(float(begin), name) for begin, name in (line.split(" ", 1) for line in (directory / "phases").read_text().splitlines())]
    print(markdown(*analyze(data, phases), phases))


if __name__ == "__main__":
    if len(sys.argv) < 3 or sys.argv[1] not in ("start", "phase", "report") or (sys.argv[1] == "phase") != (len(sys.argv) == 4):
        sys.exit(__doc__)
    {"start": start, "phase": phase, "report": report}[sys.argv[1]](pathlib.Path(sys.argv[2]).resolve(), *sys.argv[3:])
