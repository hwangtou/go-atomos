//! Single-activation Tokio mailbox. Cluster authority stays with the Go host.
mod atomos {
    tonic::include_proto!("atomos");
    pub mod worker {
        pub mod v1 {
            tonic::include_proto!("atomos.worker.v1");
        }
    }
}
mod hello {
    tonic::include_proto!("hello");
}
use atomos::worker::v1::{
    host_client::HostClient,
    result::Outcome,
    worker_server::{Worker, WorkerServer},
    Call, Result as Reply, Turn,
};
use hello::{HelloReply, HelloRequest};
use prost::Message;
use std::{env, time::Duration};
use tokio::{
    net::TcpListener,
    sync::{mpsc, oneshot},
    time::{timeout_at, Instant},
};
use tokio_stream::wrappers::TcpListenerStream;
use tonic::{
    transport::{Channel, Server},
    Request, Response, Status,
};

type ResponseTx = oneshot::Sender<Result<Reply, Status>>;
struct Mailbox {
    queue: mpsc::Sender<(Turn, Instant, ResponseTx)>,
    credential: String,
}

#[tonic::async_trait]
impl Worker for Mailbox {
    async fn dispatch(&self, request: Request<Turn>) -> Result<Response<Reply>, Status> {
        if request
            .metadata()
            .get("authorization")
            .map(|v| v.as_bytes())
            != Some(self.credential.as_bytes())
        {
            return Err(Status::unauthenticated("invalid session"));
        }
        let turn = request.into_inner();
        if turn.remaining_nanos <= 0
            || turn.actor.is_none()
            || turn.request_id.is_empty()
            || turn.trace_id.is_empty()
            || turn.method != "Greeter.SayHello"
        {
            return Err(Status::invalid_argument("invalid turn"));
        }
        let end = Instant::now() + Duration::from_nanos(turn.remaining_nanos as u64);
        let (tx, rx) = oneshot::channel();
        self.queue
            .try_send((turn, end, tx))
            .map_err(|_| Status::resource_exhausted("mailbox full"))?;
        let mut response = rx
            .await
            .map_err(|_| Status::unavailable("mailbox closed"))??;
        let memory_bytes = std::fs::read_to_string("/proc/self/status")
            .ok()
            .and_then(|data| {
                data.lines()
                    .find(|s| s.starts_with("VmRSS:"))
                    .and_then(|s| s.split_whitespace().nth(1)?.parse::<u64>().ok())
            })
            .unwrap_or(0)
            * 1024;
        response.worker = Some(atomos::worker::v1::WorkerInfo {
            language: "Rust".into(),
            version: env!("CARGO_PKG_VERSION").into(),
            memory_bytes,
        });
        Ok(Response::new(response))
    }
}

fn greet(prefix: &str, name: &str) -> HelloReply {
    HelloReply {
        message: format!("{prefix}, {name}!"),
    }
}

async fn handle(
    turn: Turn,
    mut host: HostClient<Channel>,
    token: &str,
    end: Instant,
) -> Result<Reply, Status> {
    let input = HelloRequest::decode(turn.input.as_slice())
        .map_err(|_| Status::invalid_argument("input"))?;
    if let Some(next) = input.name.strip_prefix('>') {
        let mut req = Request::new(Call {
            capability: turn.capability,
            input: HelloRequest {
                name: next.to_owned(),
            }
            .encode_to_vec(),
        });
        req.metadata_mut().insert(
            "authorization",
            token.parse().map_err(|_| Status::internal("session"))?,
        );
        req.set_timeout(end.saturating_duration_since(Instant::now()));
        return Ok(host.invoke(req).await?.into_inner());
    }
    Ok(Reply {
        worker: None,
        outcome: Some(Outcome::Output(
            greet(
                &hello::HelloData::decode(turn.state.as_slice())
                    .map_err(|_| Status::invalid_argument("state"))?
                    .greeting,
                &input.name,
            )
            .encode_to_vec(),
        )),
    })
}

#[tokio::main(worker_threads = 2)]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let credential = format!("Bearer {}", env::var("ATOMOS_SESSION")?);
    let host = HostClient::connect(format!("http://{}", env::var("ATOMOS_HOST")?)).await?;
    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let (queue, mut rx) = mpsc::channel::<(Turn, Instant, ResponseTx)>(16);
    let worker = Mailbox {
        queue,
        credential: credential.clone(),
    };
    tokio::spawn(async move {
        while let Some((turn, end, mut reply)) = rx.recv().await {
            // Queue time consumes the same deadline. Dropping an RPC drops its
            // receiver, so queued work and in-flight child calls are canceled.
            if reply.is_closed() {
                continue;
            }
            let expired = || Status::deadline_exceeded("turn expired");
            if end <= Instant::now() {
                let _ = reply.send(Err(expired()));
                continue;
            }
            tokio::select! {
                biased;
                _ = reply.closed() => continue,
                result = timeout_at(end, handle(turn, host.clone(), &credential, end)) => {
                    let _ = reply.send(result.unwrap_or_else(|_| Err(expired())));
                }
            }
        }
    });
    println!("{}", listener.local_addr()?);
    Server::builder()
        .add_service(WorkerServer::new(worker))
        .serve_with_incoming(TcpListenerStream::new(listener))
        .await?;
    Ok(())
}

#[test]
fn conformance() {
    let v: serde_json::Value =
        serde_json::from_str(include_str!("../../../conformance/v3/vectors.json")).unwrap();
    let hex = v["IdentityHex"].as_str().unwrap();
    let bytes: Vec<_> = (0..hex.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
        .collect();
    let id = atomos::IdInfo::decode(&*bytes).unwrap();
    assert_eq!(id.encode_to_vec(), bytes);
    assert_eq!(id.instance_id.to_string(), v["Identity"]["instanceId"]);
    assert_eq!(id.atom, v["Identity"]["atom"]);
    for s in v["Shards"].as_array().unwrap() {
        let key = format!(
            "{}\0{}",
            s["Element"].as_str().unwrap(),
            s["Atom"].as_str().unwrap()
        );
        let h = key.bytes().fold(14695981039346656037u64, |a, b| {
            (a ^ b as u64).wrapping_mul(1099511628211)
        });
        assert_eq!(h % s["Count"].as_u64().unwrap(), s["Shard"]);
    }
    assert_eq!(
        greet("Hello", v["Greeter"]["Name"].as_str().unwrap()).message,
        v["Greeter"]["Reply"]
    );
    for spec in v["Errors"].as_object().unwrap().values() {
        let e = atomos::Error {
            code: spec["Code"].as_i64().unwrap(),
            ..Default::default()
        };
        assert_eq!(atomos::Error::decode(&*e.encode_to_vec()).unwrap(), e);
    }
}
