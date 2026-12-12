"""Forwards a unix socket to the Docker socket, so R5 can take node-a's Docker connection away and give it back.

python3 docker_forward.py LISTEN TARGET [GID]: LISTEN is created 0660, owned by GID like the Docker socket.
"""

import asyncio
import os
import sys
from pathlib import Path

CHUNK = 64 << 10


async def pipe(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
    try:
        while data := await reader.read(CHUNK):
            writer.write(data)
            await writer.drain()
        if writer.can_write_eof():
            writer.write_eof()
    except OSError:
        writer.close()


async def forward(target: str, client_r: asyncio.StreamReader, client_w: asyncio.StreamWriter) -> None:
    try:
        docker_r, docker_w = await asyncio.open_unix_connection(target)
    except OSError:
        client_w.close()
        return
    await asyncio.gather(pipe(client_r, docker_w), pipe(docker_r, client_w))
    client_w.close()
    docker_w.close()


async def main(listen: str, target: str, gid: int) -> None:
    Path(listen).unlink(missing_ok=True)
    server = await asyncio.start_unix_server(lambda r, w: forward(target, r, w), listen)
    os.chown(listen, 0, gid)
    Path(listen).chmod(0o660)  # noqa: S103 - the Docker socket's own mode
    async with server:
        await server.serve_forever()


if __name__ == "__main__":
    asyncio.run(main(sys.argv[1], sys.argv[2], int(sys.argv[3]) if len(sys.argv) > 3 else 0))
