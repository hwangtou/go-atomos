fn main() {
    tonic_build::configure()
        .compile_protos(
            &[
                "../../worker/v1/worker.proto",
                "../../examples/hello_world/api/hello.proto",
            ],
            &["../../"],
        )
        .unwrap();
}
