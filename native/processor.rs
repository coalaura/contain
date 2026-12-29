//! Describe the configured processor using the backend's guest-visible features.

use super::topology::CpuidFn;
use crate::CpuidLeaf;
use std::io::Write;
use x86defs::cpuid::CpuidFunction;
use x86defs::cpuid::ExtendedFeatureSubleaf0Ebx;
use x86defs::cpuid::ExtendedStateEnumerationSubleaf0Eax;
use x86defs::cpuid::Vendor;
use x86defs::cpuid::VersionAndFeaturesEcx;
use zerocopy::IntoBytes;

pub const BRAND_LEAVES: [u32; 3] = [
	CpuidFunction::ExtendedBrandingString1.0,
	CpuidFunction::ExtendedBrandingString2.0,
	CpuidFunction::ExtendedBrandingString3.0,
];

pub(super) fn brand(vendor: Vendor, threads: u32, max: u32, cpuid: CpuidFn<'_>) -> [CpuidLeaf; 3] {
	let maker = match vendor {
		Vendor::INTEL => "Intel",
		Vendor::AMD => "AMD",
		Vendor::HYGON => "Hygon",
		_ => "x86-64",
	};
	let feature = vector_feature(max, cpuid);

	// CPUID encodes the 48-byte brand in three successive sets of four little-endian registers.
	let mut registers = [[0u32; 4]; 3];
	write!(registers.as_mut_bytes(), "{maker} {threads}-Thread Processor ({feature})").expect("brand fits in 48 bytes");
	std::array::from_fn(|index| CpuidLeaf::new(BRAND_LEAVES[index], registers[index]))
}

fn vector_feature(max: u32, cpuid: CpuidFn<'_>) -> &'static str {
	let features = VersionAndFeaturesEcx::from(cpuid(CpuidFunction::VersionAndFeatures.0, 0)[2]);

	// OSXSAVE depends on the guest OS, which has not booted yet. Check supported state instead.
	if features.avx() && features.xsave() && max >= CpuidFunction::ExtendedStateEnumeration.0 {
		let state = ExtendedStateEnumerationSubleaf0Eax::from(cpuid(CpuidFunction::ExtendedStateEnumeration.0, 0)[0]);
		if state.avx() {
			let extended = ExtendedFeatureSubleaf0Ebx::from(cpuid(CpuidFunction::ExtendedFeatures.0, 0)[1]);
			if extended.avx512f() && state.opmask() && state.zmmhi() && state.zmm16_31() {
				return "AVX-512F";
			}

			return if extended.avx2() { "AVX2" } else { "AVX" };
		}
	}

	if features.sse4_2() {
		"SSE4.2"
	} else if features.sse4_1() {
		"SSE4.1"
	} else {
		"SSE2"
	}
}

#[cfg(test)]
mod tests {
	use super::*;
	use crate::CpuidLeafSet;
	use crate::x86::tests::FakeCpuid;
	use crate::x86::topology::topology_cpuid;
	use vm_topology::processor::TopologyBuilder;

	#[test]
	fn brand_uses_logical_count_and_supported_state() {
		let features = VersionAndFeaturesEcx::new().with_sse4_2(true).with_xsave(true).with_avx(true);
		let extended = ExtendedFeatureSubleaf0Ebx::new().with_avx2(true).with_avx512f(true);

		for (vendor, state, threads, expected) in [
			(Vendor::INTEL, 0x03, 1, "Intel 1-Thread Processor (SSE4.2)"),
			(Vendor::AMD, 0x07, 6, "AMD 6-Thread Processor (AVX2)"),
			(Vendor::AMD, 0xe7, 7, "AMD 7-Thread Processor (AVX-512F)"),
		] {
			let cpu = FakeCpuid::new(vendor, 13)
				.with(1, 0, [0, 0, features.into(), 0])
				.with(7, 0, [0, extended.into(), 0, 0])
				.with(13, 0, [state, 0, 0, 0]);
			let topology = TopologyBuilder::new_x86().build(threads).unwrap();
			let mut leaves = Vec::new();
			topology_cpuid(&topology, &|leaf, index| cpu.query(leaf, index), &mut leaves).unwrap();
			let guest = CpuidLeafSet::new(leaves);
			let query = |leaf| guest.result(leaf, 0, &cpu.query(leaf, 0));
			assert_eq!(query(1)[2], cpu.query(1, 0)[2]);
			assert_eq!(query(7), cpu.query(7, 0));

			let registers = [0x80000002, 0x80000003, 0x80000004].map(query);
			let bytes = registers.as_bytes();
			assert_eq!(&bytes[..expected.len()], expected.as_bytes());
			assert!(bytes[expected.len()..].iter().all(|&byte| byte == 0));
		}
	}
}
