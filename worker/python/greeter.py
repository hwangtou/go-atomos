"""A local Greeter handler. The Go host owns identity and serial execution."""
import asyncio
import hmac
import json
import os
import platform
import resource
from pathlib import Path

import grpc
from google.protobuf.json_format import ParseDict
import atomos_pb2
import hello_pb2 as hello
from worker.v1 import worker_pb2 as pb, worker_pb2_grpc as rpc


def greet(name, prefix="Hello"):
    return hello.HelloReply(message=f"{prefix}, {name}!")


class Greeter(rpc.WorkerServicer):
    def __init__(self, host):
        self.host = host
        self.credential = "Bearer " + os.environ["ATOMOS_SESSION"]

    async def Dispatch(self, turn, context):
        auth = [v for k, v in context.invocation_metadata() if k == "authorization"]
        if len(auth) != 1 or not hmac.compare_digest(auth[0], self.credential):
            await context.abort(grpc.StatusCode.UNAUTHENTICATED, "invalid session")
        if (not turn.HasField("actor") or not turn.trace_id or not turn.request_id
                or turn.method != "Greeter.SayHello" or turn.remaining_nanos <= 0):
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "invalid turn")
        name = hello.HelloRequest.FromString(turn.input).name
        if name.startswith(">"):
            # The test application grants one fixed next hop. Awaiting it
            # keeps the turn occupied and propagates RPC cancellation.
            call = pb.Call(capability=turn.capability,
                           input=hello.HelloRequest(name=name[1:]).SerializeToString())
            budget = turn.remaining_nanos / 1e9
            if context.time_remaining() is not None:
                budget = min(budget, context.time_remaining())
            result = await self.host.Invoke(call, timeout=budget,
                                          metadata=(("authorization", self.credential),))
        else:
            state = hello.HelloData.FromString(turn.state)
            result = pb.Result(output=greet(name, state.greeting).SerializeToString())
        result.worker.CopyFrom(pb.WorkerInfo(
            language="Python", version=platform.python_version(),
            memory_bytes=resource.getrusage(resource.RUSAGE_SELF).ru_maxrss * 1024))
        return result


def conformance():
    path = Path(__file__).resolve().parents[2] / "conformance/v3/vectors.json"
    v = json.loads(path.read_text(encoding="utf-8"))
    identity = ParseDict(v["Identity"], atomos_pb2.IDInfo())
    assert identity.SerializeToString(deterministic=True).hex() == v["IdentityHex"]
    for s in v["Shards"]:
        h = 14695981039346656037
        for byte in (s["Element"] + "\0" + s["Atom"]).encode():
            h = ((h ^ byte) * 1099511628211) % (1 << 64)
        assert h % s["Count"] == s["Shard"]
    assert greet(v["Greeter"]["Name"]).message == v["Greeter"]["Reply"]
    assert v["Callback"]["Expired"] == v["Deadlines"]["AfterAdmission"]
    assert v["Errors"]["ErrCodeStaleFence"]["Code"] == v["Takeover"]["StaleWrite"]


async def main():
    conformance()
    async with grpc.aio.insecure_channel(os.environ["ATOMOS_HOST"]) as channel:
        server = grpc.aio.server(maximum_concurrent_rpcs=16)
        rpc.add_WorkerServicer_to_server(Greeter(rpc.HostStub(channel)), server)
        port = server.add_insecure_port("127.0.0.1:0")
        await server.start()
        print(f"127.0.0.1:{port}", flush=True)
        await server.wait_for_termination()


if __name__ == "__main__":
    asyncio.run(main())
