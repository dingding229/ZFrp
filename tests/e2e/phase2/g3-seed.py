"""Insert only a test release fixture into this suite's disposable panel DB."""
import platform
import sqlite3

arch = {'x86_64': 'amd64', 'aarch64': 'arm64'}.get(platform.machine())
if not arch:
    raise RuntimeError('unsupported fixture architecture')
with open('/work/g3-archive-sha') as f:
    digest = f.read().strip()
if len(digest) != 64 or any(c not in '0123456789abcdef' for c in digest):
    raise RuntimeError('invalid fixture digest')
version = '0.72.2-g3fixture'
name = f'frp_{version}_linux_{arch}.tar.gz'
with sqlite3.connect('/paneldata/zfrp.db', timeout=20) as db:
    db.execute("INSERT INTO frp_releases(version,support,prerelease,fetched_at) VALUES(?,'untested',1,0)", (version,))
    db.execute("INSERT INTO frp_release_assets(version,os,arch,file_name,sha256) VALUES(?,'linux',?,?,?)", (version, arch, name, digest))
