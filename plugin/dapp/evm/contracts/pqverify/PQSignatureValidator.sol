// SPDX-License-Identifier: BSD-3-Clause
pragma solidity 0.8.39;

/// Minimal ERC-1271 example for chains with ForkEVMPQVerify active.
/// The application supplies its domain-separated digest and enforces replay protection.
contract PQSignatureValidator {
    address private constant PQVERIFY = address(0x200004);
    bytes32 public immutable publicKey;

    constructor(bytes32 key) {
        publicKey = key;
    }

    function isValidSignature(bytes32 digest, bytes calldata signature)
        external view returns (bytes4)
    {
        if (signature.length != 7740) return 0xffffffff;
        (bool ok, bytes memory result) = PQVERIFY.staticcall(
            abi.encodePacked(publicKey, digest, signature)
        );
        if (ok && result.length == 32 && abi.decode(result, (uint256)) == 1) {
            return 0x1626ba7e;
        }
        return 0xffffffff;
    }
}
