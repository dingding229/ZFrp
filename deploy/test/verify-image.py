"""Verify the two Linux OCI images without starting either of them."""
import json
import struct
import sys
import tarfile

MACHINE = {"amd64": 62, "arm64": 183, "arm": 40}


def check(ok, message):
    if not ok:
        raise ValueError(message)


with tarfile.open(sys.argv[1]) as archive:
    def blob(descriptor):
        return archive.extractfile("blobs/" + descriptor["digest"].replace(":", "/"))

    def read_json(descriptor):
        with blob(descriptor) as stream:
            return json.load(stream)

    def linux_manifests(index):
        for item in index["manifests"]:
            if item.get("mediaType") == "application/vnd.oci.image.index.v1+json":
                yield from linux_manifests(read_json(item))
            elif item.get("platform", {}).get("os") == "linux":
                yield item["platform"]["architecture"], item

    index = json.load(archive.extractfile("index.json"))
    entries = list(linux_manifests(index))
    manifests = dict(entries)
    check(len(entries) == len(manifests), "duplicate Linux platforms in OCI manifest")
    check(manifests.keys() == {"amd64", "arm64"}, "expected linux/amd64 and linux/arm64")
    for arch, descriptor in sorted(manifests.items()):
        manifest = read_json(descriptor)
        config = read_json(manifest["config"])
        check((config["os"], config["architecture"], config["config"]["User"]) ==
              ("linux", arch, "10001:10001"), "incorrect platform or user")
        files = {}
        cap_path = "usr/local/bin/zfrp-start"
        app_path = "usr/local/bin/zfrp"
        check(config["config"]["Entrypoint"] == ["/" + cap_path], "incorrect entrypoint")
        for layer in manifest["layers"]:
            with blob(layer) as stream, tarfile.open(fileobj=stream, mode="r|*") as fs:
                for info in fs:
                    name = info.name.removeprefix("./")
                    if name.startswith("app/web/assets/") and name.endswith(".js") and info.size:
                        files["frontend javascript"] = True
                    if name == cap_path:
                        attr = info.pax_headers.get("SCHILY.xattr.security.capability", "").encode("utf-8", "surrogateescape")
                        check(len(attr) in (20, 24), "missing entrypoint security.capability xattr")
                        magic, permitted, inherited, high_permitted, high_inherited = struct.unpack_from("<5I", attr)
                        check(magic in (0x02000000, 0x03000000) and (permitted, inherited, high_permitted, high_inherited) == (257, 0, 0, 0),
                              "entrypoint caps must be permitted CHOWN and SETPCAP only")
                    if name == app_path:
                        check("SCHILY.xattr.security.capability" not in info.pax_headers, "application binary must not carry capabilities")
                    if name.startswith("app/agents/") or name in (cap_path, app_path):
                        if info.issym():
                            files[name] = info.linkname
                        else:
                            data = fs.extractfile(info).read(20)
                            check(data[:4] == b"\x7fELF" and data[5] == 1 and info.mode & 0o111,
                                  f"{name} isn't a little-endian executable ELF")
                            files[name] = struct.unpack_from("<H", data, 18)[0]
                    if name in ("data", "var/lib/zfrp-agent"):
                        files[name] = (info.uid, info.gid, info.mode)
                    if info.size and name in ("app/web/index.html", "etc/ssl/certs/ca-certificates.crt",
                                              "usr/share/zoneinfo/America/New_York"):
                        files[name] = True
        check(files[app_path] == MACHINE[arch], "incorrect panel executable architecture")
        check(files[cap_path] == MACHINE[arch], "incorrect entrypoint executable architecture")
        for agent, machine in MACHINE.items():
            value = files[f"app/agents/zfrp-linux-{agent}"]
            if value == "/usr/local/bin/zfrp":
                value = files["usr/local/bin/zfrp"]
            check(value == machine, f"incorrect {agent} agent architecture")
        for directory in ("data", "var/lib/zfrp-agent"):
            check(files[directory] == (10001, 10001, 0o700), f"incorrect permissions: {directory}")
        for asset in ("app/web/index.html", "frontend javascript", "etc/ssl/certs/ca-certificates.crt",
                      "usr/share/zoneinfo/America/New_York"):
            check(files.get(asset), f"missing image resource: {asset}")
        print(f"linux/{arch}: OCI manifest, executable architectures (amd64/arm64/arm), assets, permissions and permitted-only CHOWN/SETPCAP xattr verified")
