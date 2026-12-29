// presence asks the person at this Mac to agree with their fingerprint or
// password. The key never leaves the security chip, and the chip signs only after
// the person agreed: whoever has this file or the key's blob still cannot sign.
//
//   presence key                    prints the blob and the public key, base64
//   presence sign BLOB REASON       signs standard input, prints the signature, base64
//
// Exit 2: the person said no. Exit 3: this Mac has no such chip.
import CryptoKit
import Foundation
import LocalAuthentication

func fail(_ code: Int32, _ why: String) -> Never {
	FileHandle.standardError.write(Data((why + "\n").utf8))
	exit(code)
}

guard SecureEnclave.isAvailable else { fail(3, "This Mac has no Secure Enclave.") }
let args = CommandLine.arguments
do {
	switch args.count > 1 ? args[1] : "" {
	case "key":
		var error: Unmanaged<CFError>?
		guard let access = SecAccessControlCreateWithFlags(nil, kSecAttrAccessibleWhenUnlockedThisDeviceOnly, [.privateKeyUsage, .userPresence], &error) else {
			fail(1, "\(error!.takeRetainedValue())")
		}
		let key = try SecureEnclave.P256.Signing.PrivateKey(accessControl: access)
		print(key.dataRepresentation.base64EncodedString())
		print(key.publicKey.x963Representation.base64EncodedString())
	case "sign" where args.count == 4:
		guard let blob = Data(base64Encoded: args[2]) else { fail(1, "Not a key.") }
		let context = LAContext()
		context.localizedReason = args[3]
		let key = try SecureEnclave.P256.Signing.PrivateKey(dataRepresentation: blob, authenticationContext: context)
		print(try key.signature(for: FileHandle.standardInput.readDataToEndOfFile()).derRepresentation.base64EncodedString())
	default:
		fail(1, "usage: presence key | sign BLOB REASON")
	}
} catch {
	let e = error as NSError
	let no = [LAError.userCancel.rawValue, LAError.systemCancel.rawValue, LAError.appCancel.rawValue, LAError.authenticationFailed.rawValue, LAError.userFallback.rawValue]
	fail(e.domain == LAError.errorDomain && no.contains(e.code) || e.code == Int(errSecUserCanceled) || e.code == Int(errSecAuthFailed) ? 2 : 1, e.localizedDescription)
}
