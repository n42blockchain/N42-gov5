use anyhow::{bail, ensure, Result};
use bincode::Options;
use methods::{SHA_CHAIN_ELF, SHA_CHAIN_ID};
use risc0_ethereum_contracts::encode_seal;
use risc0_zkvm::{
    compute_image_id, default_prover, sha::Digestible, Digest, ExecutorEnv,
    Groth16ReceiptVerifierParameters, InnerReceipt, ProverOpts, Receipt, VerifierContext,
};
use serde_json::json;
use std::{env, fs, time::Instant};

fn check_input(data: &[u8]) -> Result<()> {
    ensure!(data.len() == 192, "six ABI words required");
    ensure!(
        data[32..44] == [0; 12] && data[44..64] != [0; 20],
        "address"
    );
    ensure!(
        data[64..96] != [0; 32] && data[96..128] != [0; 32],
        "identity"
    );
    ensure!(data[160..188] == [0; 28], "uint32 padding");
    ensure!(
        (1..=10000).contains(&u32::from_be_bytes(data[188..].try_into()?)),
        "rounds"
    );
    Ok(())
}

fn main() -> Result<()> {
    for key in ["RISC0_DEV_MODE", "RISC0_MOCK_IMAGE_ID", "RISC0_SKIP_BUILD"] {
        ensure!(env::var_os(key).is_none(), "forbidden setting {key}");
    }
    let id = Digest::from(SHA_CHAIN_ID);
    ensure!(
        compute_image_id(SHA_CHAIN_ELF)? == id,
        "guest image mismatch"
    );
    let params = Groth16ReceiptVerifierParameters::default();
    let mut info = json!({
        "image":hex::encode(id.as_bytes()), "version":risc0_zkvm::VERSION,
        "parameters":hex::encode(params.digest().as_bytes()),
        "control_root":hex::encode(params.control_root.as_bytes()),
        "bn254_rust":hex::encode(params.bn254_control_id.as_bytes()),
        "vk":hex::encode(params.verifying_key.digest().as_bytes()),
        "elf_bytes":SHA_CHAIN_ELF.len(),
    });
    ensure!(
        info["version"] == "3.1.0" && &info["parameters"].as_str().unwrap()[..8] == "e71e6620",
        "version or selector"
    );
    let args: Vec<_> = env::args().collect();
    if args.len() == 3 && args[1] == "info" {
        fs::write(&args[2], SHA_CHAIN_ELF)?;
        println!("{info}");
        return Ok(());
    }
    ensure!(
        args.len() == 5,
        "prove|verify INPUT_HEX RECEIPT_PATH TRUSTED_IMAGE_HEX"
    );
    ensure!(hex::decode(&args[4])? == id.as_bytes(), "untrusted image");
    let data = hex::decode(&args[2])?;
    check_input(&data)?;
    let receipt: Receipt = match args[1].as_str() {
        "prove" => {
            ensure!(env::var("RISC0_PROVER")? == "ipc", "ipc required");
            let input = ExecutorEnv::builder().write_slice(&data).build()?;
            let start = Instant::now();
            let proof =
                default_prover().prove_with_opts(input, SHA_CHAIN_ELF, &ProverOpts::groth16())?;
            info["prove_ms"] = json!(start.elapsed().as_secs_f64() * 1000.);
            info["segments"] = json!(proof.stats.segments);
            info["cycles"] = json!(proof.stats.total_cycles);
            info["user_cycles"] = json!(proof.stats.user_cycles);
            proof.receipt
        }
        "verify" => {
            ensure!(fs::metadata(&args[3])?.len() < 1048576, "oversized receipt");
            bincode::DefaultOptions::new()
                .with_fixint_encoding()
                .with_limit(1048576)
                .reject_trailing_bytes()
                .deserialize(&fs::read(&args[3])?)?
        }
        _ => bail!("unknown mode"),
    };
    let start = Instant::now();
    let InnerReceipt::Groth16(ref g) = receipt.inner else {
        bail!("expected Groth16")
    };
    ensure!(
        g.seal.len() == 256 && g.verifier_parameters == params.digest(),
        "Groth16 format"
    );
    // verify_with_context binds Halted(0), the journal and an empty assumptions list.
    receipt.verify_with_context(&VerifierContext::default().with_dev_mode(false), id)?;
    info["verify_ms"] = json!(start.elapsed().as_secs_f64() * 1000.);
    let journal = &receipt.journal.bytes;
    ensure!(
        journal.len() == 224 && journal[..192] == data,
        "task binding"
    );
    let seal = encode_seal(&receipt)?;
    ensure!(
        seal.len() == 260 && seal[4..] == g.seal && seal[..4] == [0xe7, 0x1e, 0x66, 0x20],
        "bad seal"
    );
    info["journal"] = json!(hex::encode(journal));
    info["journal_digest"] = json!(hex::encode(receipt.journal.digest().as_bytes()));
    info["claim"] = json!(hex::encode(receipt.claim()?.digest().as_bytes()));
    info["seal"] = json!(hex::encode(seal));
    let raw = bincode::serialize(&receipt)?;
    info["receipt_bytes"] = json!(raw.len());
    if args[1] == "prove" {
        use std::io::Write;
        fs::File::create_new(&args[3])?.write_all(&raw)?;
    }
    println!("{info}");
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn canonical_words() {
        let mut b = [0; 192];
        for i in [31, 63, 95, 127, 191] {
            b[i] = 1;
        }
        assert!(check_input(&b).is_ok());
        for i in [32, 43, 160, 187] {
            b[i] = 1;
            assert!(check_input(&b).is_err());
            b[i] = 0;
        }
        for n in [0u32, 1, 10000, 10001] {
            b[188..].copy_from_slice(&n.to_be_bytes());
            assert_eq!(check_input(&b).is_ok(), (1..=10000).contains(&n));
        }
    }
}
