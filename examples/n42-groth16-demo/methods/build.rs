use std::env;
use std::path::Path;

fn main() {
    // The guest includes Rust panic locations in its image. Keep checkout paths out of the ID.
    let wrapper = Path::new(env!("CARGO_MANIFEST_DIR")).join("guest-rustc.sh");
    println!("cargo:rerun-if-changed=guest-rustc.sh");
    env::set_var("RUSTC_WRAPPER", wrapper);
    risc0_build::embed_methods();
}
