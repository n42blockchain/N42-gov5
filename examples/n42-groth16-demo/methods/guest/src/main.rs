#![no_main]

use risc0_zkvm::{
    guest::env,
    sha::{Impl, Sha256},
};

risc0_zkvm::guest::entry!(main);

fn main() {
    // Read the six canonical ABI words. No result is accepted on stdin.
    let mut journal = [0u8; 224];
    env::read_slice(&mut journal[..192]);
    assert_eq!(&journal[32..44], &[0; 12]);
    assert_ne!(&journal[64..96], &[0; 32]);
    assert_eq!(&journal[160..188], &[0; 28]);
    let rounds = u32::from_be_bytes(journal[188..192].try_into().unwrap());
    assert!((1..=10_000).contains(&rounds));
    let mut value: [u8; 32] = journal[128..160].try_into().unwrap();
    for _ in 0..rounds {
        let next = Impl::hash_bytes(&value);
        value.copy_from_slice(next.as_bytes());
    }
    journal[192..].copy_from_slice(&value);
    env::commit_slice(&journal);
}
