//go:build rpctest && (darwin || linux)

package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"

	chainidentity "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/chaincfg"
	scommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
)

func TestNativeMDevelopmentStartupUsesManifestSlot(t *testing.T) {
	// Golden from xaplib indexapi.Identity.Manifest using synthetic relation
	// pins, stock BTC/SN genesis hashes, and slot 0 for SatoshiNet. It does
	// not claim live Bitcoin evidence or a loaded relation verifier.
	const (
		instance = "3dbe1f64d8effe38653d48e7107fd2b9d1847a17509bca69697aa0a1d4ffddf1"
		universe = "41fe319b7a1a96071099861fc1751cee1f54abf922046a2b36d6f126386955fc"
		genesis  = "0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206"
		manifest = "WEFQLWVmZmVjdGl2ZS1sZWRnZXIvbm90ZWlkLXYyAG5vdGVpZC1pbnN0YW5jZS92MgB2KzLE7y" +
			"6r/Xu/ZoIpf45/QJbe/EulnLKVEeDJj1IWJIAgCgEAAgABAgcAAkH+MZt6GpYHEJmGH8F1HO4f" +
			"VKv5IgRqKzbW8SY4aVX8AoAgAgIFB3JlZ3Rlc3QwZjkxODhmMTNjYjdiMmM3MWYyYTMzNWUzYT" +
			"RmYzMyOGJmNWJlYjQzNjAxMmFmY2E1OTBiMWExMTQ2NmUyMjA2ggIAB3JlZ3Rlc3Q2MjMxYTA5" +
			"NjVjZDFjMzMwNThjOTJjZmQyNjZhY2I4MGNkZmU5Y2UwMzgyOGVmNDE1NjYwYzg0MzU5ZTFmMm" +
			"NmAV54YXAtb3V0cG9pbnQtc2VtaS10cmFuc2Zlci12MS05NWIxZjllMjExOTAwNzUzNzI0NWY1" +
			"NzU1NjMzYWRjZjViOTk2ZmM4OGNkYjc1MjRkNzMwZDMwOWFhMWQzYjUwLUQz2PWnGja5wyQPCa" +
			"X7kLSnVZr7TmUoVEQEEy4CU3M="
	)
	for _, name := range []string{rpctestNativeMEnv, nativeMControlEnv, rpctestNativeFEnv, nativeFControlEnv,
		rpctestNativeTEnv, nativeTControlEnv, rpctestETHNativeTEnv, nativeETHNativeTControlEnv,
		"SATOSHINET_RPCTEST_POS_V2_HEIGHT", "SATOSHINET_RPCTEST_XAP_COMBINED"} {
		if value, ok := os.LookupEnv(name); ok {
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Setenv(name, value) })
		}
	}
	params := &chaincfg.RegressionNetParams
	oldChain := chainidentity.CHAIN
	t.Cleanup(func() { chainidentity.CHAIN = oldChain })
	chainidentity.CHAIN = params.Name

	if profile, err := devBTCNativeEarlyRPCTestConfig(params, false); profile != nil || err != nil {
		t.Fatalf("ordinary development start must remain ordinary: profile=%v err=%v", profile != nil, err)
	}
	t.Setenv(nativeMControlEnv, "3") // describes the existing fixture; this test never opens the FD
	base := fmt.Sprintf(`{"socket":"/tmp/xap-native-m-startup-test.sock","instance":%q,"bitcoin_genesis":%q,"universe":%q,"bootstrap_pubkey":%q`,
		instance, genesis, universe, chainidentity.GetBootstrapPubKey())

	t.Setenv(rpctestNativeMEnv, base+"}")
	if profile, err := devBTCNativeEarlyRPCTestConfig(params, false); profile != nil || err == nil || !strings.Contains(err.Error(), "missing the XAP instance manifest") {
		t.Fatalf("missing identity must not select legacy M: profile=%v err=%v", profile != nil, err)
	}
	t.Setenv(rpctestNativeMEnv, base+`,"instance_manifest":"AA=="}`)
	if profile, err := devBTCNativeEarlyRPCTestConfig(params, false); profile != nil || err == nil {
		t.Fatalf("wrong identity must not select legacy M: profile=%v err=%v", profile != nil, err)
	}

	t.Setenv(rpctestNativeMEnv, base+fmt.Sprintf(`,"instance_manifest":%q}`, manifest))
	profile, err := devBTCNativeEarlyRPCTestConfig(params, false)
	if err != nil || profile == nil || !profile.RPCTestNativeMHasExplicitSlot() || profile.FirstHeight != params.POSV2Height {
		t.Fatalf("existing development M entry did not select the verified default: profile=%v err=%v", profile != nil, err)
	}
	context := wire.NativeXAPContext{Universe: profile.Universe, ExecChain: [2]byte{1, 2}}
	locator := make([]byte, 34)
	locator[1], locator[2] = 2, 1
	ascend, err := scommon.EncodePureXAPAscendScript(locator)
	if err != nil {
		t.Fatal(err)
	}
	pay := make([]byte, 34)
	pay[0], pay[1] = 0x51, 0x20
	output := wire.NativeXAPBTCInboundMOutput{EntryCount: 2, Ciphertext: make([]byte, 128)}
	for _, slot := range []byte{0, 37} {
		_, frame, err := wire.NewNativeXAPBTCInboundMSlottedBase(context, profile.TxVersion, ascend, pay, output, slot, wire.MaxBlockPayload)
		if err != nil {
			t.Fatal(err)
		}
		got, gotFrame, err := profile.ParseRPCTestNativeMAnchor(frame.FullBytes(), wire.MaxBlockPayload)
		if slot != 0 {
			if err == nil {
				t.Fatal("wrong slot was accepted by the verified profile")
			}
			continue
		}
		if err != nil || gotFrame.TxID() != frame.TxID() {
			t.Fatalf("authenticated slot zero must round trip: %v", err)
		}
		if decoded, present := got.NativeXAPSemiSpendChainSlot(); !present || decoded != 0 {
			t.Fatalf("slot zero lost: slot=%d present=%v", decoded, present)
		}
	}
	draft, frame, err := wire.NewNativeXAPBTCInboundMSlottedBase(context, profile.TxVersion, ascend, pay, output, 0, wire.MaxBlockPayload)
	if err != nil {
		t.Fatal(err)
	}
	// Construct a malformed prerelease frame solely for rejection tests.
	// Remove the explicit slot and adjust the enclosing CompactSize.
	raw := frame.FullBytes()
	body := bytes.Index(raw, append([]byte{2, 0, 34}, pay...))
	if body < 3 || raw[body-3] != 0xfd {
		t.Fatal("unexpected test fixture layout")
	}
	legacy := append(bytes.Clone(raw[:body+1]), raw[body+2:]...)
	binary.LittleEndian.PutUint16(legacy[body-2:body], binary.LittleEndian.Uint16(raw[body-2:body])-1)
	if _, _, err := profile.ParseRPCTestNativeMAnchor(legacy, wire.MaxBlockPayload); err == nil {
		t.Fatal("default profile treated old FE as new")
	}
	// Direct controller calls also fail closed without the manifest, even
	// when the startup configuration parser is not involved.
	unbound := blockchain.DevBTCNativeMConfig{
		ArrivalMode: blockchain.DevBTCNativeArrivalM,
		Universe: profile.Universe, TxVersion: profile.TxVersion,
		FirstHeight: profile.FirstHeight, Instance: profile.Instance,
		BitcoinGenesis: profile.BitcoinGenesis,
	}
	if _, _, err := unbound.ParseRPCTestNativeMAnchor(legacy, wire.MaxBlockPayload); err == nil {
		t.Fatal("unbound controller accepted the old M frame")
	}
	if _, err := unbound.EncodeRPCTestNativeMAnchor(draft, wire.MaxBlockPayload); err == nil {
		t.Fatal("unbound controller encoded a valid slotted M frame")
	}
	full := unbound
	full.ArrivalMode = blockchain.DevBTCNativeArrivalF
	if _, _, err := full.ParseRPCTestNativeFAnchor(legacy, wire.MaxBlockPayload); err == nil {
		t.Fatal("unbound F controller accepted a frame")
	}
	var historical wire.MsgTx
	if err := historical.DeserializeBytes(legacy); err == nil {
		t.Fatal("stock decoder accepted prerelease implicit-slot M FE")
	}
}
