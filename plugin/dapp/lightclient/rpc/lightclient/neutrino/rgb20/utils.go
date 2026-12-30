package rgb20

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/txscript"
)

// validatePsbtSighashTypes restricts every input to SIGHASH_ALL (or the unset default the signer
// treats as SIGHASH_ALL). SIGHASH_NONE/SINGLE/ANYONECANPAY do not commit the signature to the
// validated inputs and outputs, so a coordinator could mutate the transaction after collecting
// threshold signatures. Fail closed on anything else.
func validatePsbtSighashTypes(p *psbt.Packet) error {
	if p == nil {
		return fmt.Errorf("nil psbt")
	}
	for i := range p.Inputs {
		ht := p.Inputs[i].SighashType
		if ht != 0 && ht != txscript.SigHashAll {
			return fmt.Errorf("psbt input %d has unsupported sighash type %#x (only SIGHASH_ALL is allowed)", i, ht)
		}
	}
	return nil
}

// decodeBase64 解码 base64；失败返回 nil。
func decodeBase64(s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	return b
}

// decodeHex 解码 hex。
func decodeHex(s string) ([]byte, error) {
	return hex.DecodeString(strings.TrimSpace(s))
}

// decodeHexBestEffort decodes hex stored on a receive record (already validated when the signed
// request was accepted). Invalid input yields nil, which the chain rejects rather than guesses.
func decodeHexBestEffort(s string) []byte {
	b, _ := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(s), "0x"))
	return b
}

// mustJSON 序列化为 JSON；失败时 panic（内部状态编码不应失败）。
func mustJSON(v interface{}) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("rgb20 marshal json: %v", err))
	}
	return b
}

func unmarshalJSON(data []byte, v interface{}) error {
	if len(data) == 0 {
		return fmt.Errorf("empty data")
	}
	return json.Unmarshal(data, v)
}
