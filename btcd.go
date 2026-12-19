// Copyright (c) 2013-2016 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strings"

	"golang.org/x/term"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/blockchain/indexers"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/database"
	"github.com/sat20-labs/satoshinet/limits"
	"github.com/sat20-labs/satoshinet/ossec"
	"github.com/sat20-labs/satoshinet/stp"
)

const (
	// blockDbNamePrefix is the prefix for the block database name.  The
	// database type is appended to this value to form the full block
	// database name.
	blockDbNamePrefix = "blocks"
)

var (
	cfg            *config
	defaultHomeDir = "./data" //btcutil.AppDataDir("satsnet", false)
)

// winServiceMain is only invoked on Windows.  It detects when btcd is running
// as a service and reacts accordingly.
var winServiceMain func() (bool, error)

// btcdMain is the real main function for btcd.  It is necessary to work around
// the fact that deferred functions do not run when os.Exit() is called.  The
// optional serverChan parameter is mainly used by the service code to be
// notified with the server once it is setup so it can gracefully stop it when
// requested from the service control manager.
func btcdMain(serverChan chan<- *server) (returnErr error) {
	// Load configuration and parse command line.  This function also
	// initializes logging and configures it accordingly.
	fmt.Printf("Starting btcd command is %v\n\r", os.Args)
	// homeDir := flag.String("homedir", defaultHomeDir, "all data path")
	// flag.Parse()

	tcfg, _, err := loadConfig()
	if err != nil {
		return err
	}
	cfg = tcfg
	devM, err := devBTCNativeEarlyRPCTestConfig(activeNetParams.Params, cfg.Prune != 0)
	if err != nil {
		return err
	}
	nativeMDevelopment, err := preflightNativeMExplicitSlot(devM, cfg)
	if err != nil {
		return err
	}

	// Get a channel that will be closed when a shutdown signal has been
	// triggered either from an OS signal such as SIGINT (Ctrl+C) or from
	// another subsystem such as the RPC server.
	interrupt := interruptListener()
	defer func() {
		if returnErr != nil {
			btcdLog.Errorf("Shutdown failed: %v", returnErr)
			return
		}
		btcdLog.Info("Shutdown complete")
	}()

	// Show version at startup.
	btcdLog.Infof("Version %s", version())

	// Enable http profiling server if requested.
	if cfg.Profile != "" {
		go func() {
			listenAddr := net.JoinHostPort("", cfg.Profile)
			btcdLog.Infof("Profile server listening on %s", listenAddr)
			profileRedirect := http.RedirectHandler("/debug/pprof",
				http.StatusSeeOther)
			http.Handle("/", profileRedirect)
			btcdLog.Errorf("%v", http.ListenAndServe(listenAddr, nil))
		}()
	}

	// Write cpu profile if requested.
	if cfg.CPUProfile != "" {
		f, err := os.Create(cfg.CPUProfile)
		if err != nil {
			btcdLog.Errorf("Unable to create cpu profile: %v", err)
			return err
		}
		pprof.StartCPUProfile(f)
		defer f.Close()
		defer pprof.StopCPUProfile()
	}

	// Write mem profile if requested.
	if cfg.MemoryProfile != "" {
		f, err := os.Create(cfg.MemoryProfile)
		if err != nil {
			btcdLog.Errorf("Unable to create memory profile: %v", err)
			return err
		}
		defer f.Close()
		defer pprof.WriteHeapProfile(f)
		defer runtime.GC()
	}

	// The native M development fixture never imports a legacy database.
	// All other starts retain the regular upgrade flow.
	if !nativeMDevelopment {
		if err := doUpgrades(); err != nil {
			btcdLog.Errorf("%v", err)
			return err
		}
	}

	// Return now if an interrupt signal was triggered.
	if interruptRequested(interrupt) {
		return nil
	}

	if devM == nil {
		indexer.CHAIN = activeNetParams.Name
		devM, err = devBTCNativeMRPCTestConfig(activeNetParams.Params, cfg.Prune != 0)
		if err != nil {
			return err
		}
	}
	nativeMControl, err := loadNativeMRPCTestControl(devM, cfg)
	if err != nil {
		return err
	}
	if nativeMControl != nil {
		defer nativeMControl.closeTransport()
	}

	// initialize anchor config
	anchorCfg := &anchortx.AnchorConfig{
		IndexerAccessKey: cfg.IndexerAccessKey,
		IndexerScheme: cfg.IndexerScheme,
		IndexerHost:   cfg.IndexerHost,
		IndexerProxy:  cfg.IndexerProxy,
		ChainParams:   activeNetParams.Params,
	}
	if !anchortx.StartAnchorManager(anchorCfg) {
		btcdLog.Errorf("Unable to start anchor manager")
		return err
	}
	anchortx.StartBTCLuckyMaturityLookup()
	defer func() {
		anchortx.Stop()
		anchorLog.Infof("anchor manager shutdown complete")
	}()

	var localPubKey []byte
	if cfg.Generate {
		// 挖矿就必须对出块签名，需要stp模块提供钱包签名
		err = stp.LoadSTP(cfg.HomeDir)
		if err != nil {
			btcdLog.Errorf("Unable to load STP: %v", err)
			return err
		}
		// 只有在钱包解锁之后才能启动miner
		if !stp.IsUnlocked() {
			// 创建或者解锁钱包
			err := walletInterAction(interrupt)
			if err != nil {
				btcdLog.Errorf("Unable to create/unlock wallet %v", err)
				return err
			}
			// 等索引器同步后在启动stp模块
			// err = stp.StartSTP()
			// if err != nil {
			// 	btcdLog.Errorf("Unable to start STP, %v", err)
			// 	return err
			// }
		}
		localPubKey, err = stp.GetPubKey()
		if err != nil {
			btcdLog.Errorf("GetPubKey failed %v", err)
			return err
		}
		
		if cfg.ServerPubKey == "" {
			// 引导节点 or 核心节点
			if cfg.MiningPubKey != "" {
				if len(localPubKey) > 0 {
					localPubkeyStr := hex.EncodeToString(localPubKey)
					if localPubkeyStr != cfg.MiningPubKey {
						btcdLog.Errorf("mining pubkey must be consistent with wallet pubkey")
						return fmt.Errorf("mining pubkey must be consistent with wallet pubkey")
					}
				}
			} else {
				if len(localPubKey) == 0 {
					return fmt.Errorf("mining pubkey must be set")
				}
				cfg.MiningPubKey = hex.EncodeToString(localPubKey)
			}

			pubkey, err := hex.DecodeString(cfg.MiningPubKey)
			if err != nil {
				return err
			}

			var addr btcutil.Address
			bootstrapPubkey := indexer.GetBootstrapPubKey()
			if cfg.MiningPubKey == bootstrapPubkey {
				// 引导节点本身
				addr, err = getP2TRAddress(pubkey, activeNetParams.Params)
				if err != nil {
					btcdLog.Errorf("getP2TRAddress failed, %v", err)
					return err
				}
			} else {
				bootstrapPubkeyBytes, _ := hex.DecodeString(bootstrapPubkey)
				addr, err = getP2WSHAddress(bootstrapPubkeyBytes, pubkey, activeNetParams.Params)
				if err != nil {
					btcdLog.Errorf("getP2WSHAddress failed, %v", err)
					return err
				}

				// 核心节点，一般自建索引器，或者使用引导节点的索引器
				indexerPubkey, err := anchortx.GetIndexerPubkey(cfg.MiningPubKey)
				if err != nil {
					btcdLog.Errorf("GetIndexerPubkey %s failed, %v", cfg.MiningPubKey, err)
					return err
				}
				if indexerPubkey != bootstrapPubkey && indexerPubkey != cfg.MiningPubKey {
					btcdLog.Errorf("core node should use local indexer or bootstrap indexer")
					return fmt.Errorf("core node should use local indexer or bootstrap indexer")
				}
			}
			btcdLog.Infof("mining address %s", addr)
			cfg.miningAddrs = append(cfg.miningAddrs, addr)
		} else {
			// 普通挖矿节点，需要配置接入节点（核心节点）的pubkey，如果没有配置，直接退出
			if cfg.MiningPubKey == "" || cfg.ServerPubKey == "" {
				btcdLog.Errorf("mining pubkey and server pubkey must be set when enable generate")
				return fmt.Errorf("mining pubkey and server pubkey must be set when enable generate")
			}
			pubkeyA, err := hex.DecodeString(cfg.MiningPubKey)
			if err != nil {
				btcdLog.Errorf("DecodeString %s failed, %v", cfg.MiningPubKey, err)
				return err
			}
			pubkeyB, err := hex.DecodeString(cfg.ServerPubKey)
			if err != nil {
				btcdLog.Errorf("DecodeString %s failed, %v", cfg.ServerPubKey, err)
				return err
			}
			// 索引器公钥，如果等于本地公钥，那就是自己的索引器，否则必须等于server key
			indexerPubkey, err := anchortx.GetIndexerPubkey(cfg.MiningPubKey)
			if err != nil {
				btcdLog.Errorf("GetIndexerPubkey %s failed, %v", cfg.MiningPubKey, err)
				return err
			}
			if indexerPubkey != cfg.MiningPubKey {
				if indexerPubkey != cfg.ServerPubKey {
					btcdLog.Errorf("invalid server key %s, should set to %s", cfg.ServerPubKey, indexerPubkey)
					return fmt.Errorf("invalid server key %s, should set to %s", cfg.ServerPubKey, indexerPubkey)
				}
			}
			addr, err := getP2WSHAddress(pubkeyA, pubkeyB, activeNetParams.Params)
			if err != nil {
				btcdLog.Errorf("getP2WSHAddress failed, %v", err)
				return err
			}
			btcdLog.Infof("mining address %s", addr)
			cfg.miningAddrs = append(cfg.miningAddrs, addr)
		}
	}

	// Load the block database.
	db, err := loadBlockDB()
	if err != nil {
		btcdLog.Errorf("%v", err)
		return err
	}
	defer func() {
		returnErr = closeBlockDB(db, returnErr)
	}()

	// Return now if an interrupt signal was triggered.
	if interruptRequested(interrupt) {
		return nil
	}

	// Drop indexes and exit if requested.
	//
	// NOTE: The order is important here because dropping the tx index also
	// drops the address index since it relies on it.
	if cfg.DropAddrIndex {
		if err := indexers.DropAddrIndex(db, interrupt); err != nil {
			btcdLog.Errorf("%v", err)
			return err
		}

		return nil
	}
	if cfg.DropTxIndex {
		if err := indexers.DropTxIndex(db, interrupt); err != nil {
			btcdLog.Errorf("%v", err)
			return err
		}

		return nil
	}
	if cfg.DropCfIndex {
		if err := indexers.DropCfIndex(db, interrupt); err != nil {
			btcdLog.Errorf("%v", err)
			return err
		}

		return nil
	}

	// Check if the database had previously been pruned.  If it had been, it's
	// not possible to newly generate the tx index and addr index.
	var beenPruned bool
	db.View(func(dbTx database.Tx) error {
		beenPruned, err = dbTx.BeenPruned()
		return err
	})
	if err != nil {
		btcdLog.Errorf("%v", err)
		return err
	}
	if beenPruned && cfg.Prune == 0 {
		err = fmt.Errorf("--prune cannot be disabled as the node has been "+
			"previously pruned. You must delete the files in the datadir: \"%s\" "+
			"and sync from the beginning to disable pruning", cfg.DataDir)
		btcdLog.Errorf("%v", err)
		return err
	}
	if beenPruned && cfg.TxIndex {
		err = fmt.Errorf("--txindex cannot be enabled as the node has been "+
			"previously pruned. You must delete the files in the datadir: \"%s\" "+
			"and sync from the beginning to enable the desired index", cfg.DataDir)
		btcdLog.Errorf("%v", err)
		return err
	}
	if beenPruned && cfg.AddrIndex {
		err = fmt.Errorf("--addrindex cannot be enabled as the node has been "+
			"previously pruned. You must delete the files in the datadir: \"%s\" "+
			"and sync from the beginning to enable the desired index", cfg.DataDir)
		btcdLog.Errorf("%v", err)
		return err
	}
	// If we've previously been pruned and the cfindex isn't present, it means that the
	// user wants to enable the cfindex after the node has already synced up and been
	// pruned.
	if beenPruned && !indexers.CfIndexInitialized(db) && !cfg.NoCFilters {
		err = fmt.Errorf("compact filters cannot be enabled as the node has been "+
			"previously pruned. You must delete the files in the datadir: \"%s\" "+
			"and sync from the beginning to enable the desired index. You may "+
			"use the --nocfilters flag to start the node up without the compact "+
			"filters", cfg.DataDir)
		btcdLog.Errorf("%v", err)
		return err
	}
	// If the user wants to disable the cfindex and is pruned or has enabled pruning, force
	// the user to either drop the cfindex manually or restart the node without the --nocfilters
	// flag.
	if (beenPruned || cfg.Prune != 0) && indexers.CfIndexInitialized(db) && cfg.NoCFilters {
		err = fmt.Errorf("--nocfilters flag was given but the compact filters have " +
			"previously been enabled on this node and the index data currently " +
			"exists in the database. The node has also been previously pruned and " +
			"the database would be left in an inconsistent state if the compact " +
			"filters don't get indexed now. To disable compact filters, please drop the " +
			"index completely with the --dropcfindex flag and restart the node. " +
			"To keep the compact filters, restart the node without the --nocfilters " +
			"flag")
		btcdLog.Errorf("%v", err)
		return err
	}

	// Enforce removal of txindex and addrindex if user requested pruning.
	// This is to require explicit action from the user before removing
	// indexes that won't be useful when block files are pruned.
	//
	// NOTE: The order is important here because dropping the tx index also
	// drops the address index since it relies on it.  We explicitly make the
	// user drop both indexes if --addrindex was enabled previously.
	if cfg.Prune != 0 && indexers.AddrIndexInitialized(db) {
		err = fmt.Errorf("--prune flag may not be given when the address index " +
			"has been initialized. Please drop the address index with the " +
			"--dropaddrindex flag before enabling pruning")
		btcdLog.Errorf("%v", err)
		return err
	}
	if cfg.Prune != 0 && indexers.TxIndexInitialized(db) {
		err = fmt.Errorf("--prune flag may not be given when the transaction index " +
			"has been initialized. Please drop the transaction index with the " +
			"--droptxindex flag before enabling pruning")
		btcdLog.Errorf("%v", err)
		return err
	}

	err = ossec.Init()
	if err != nil {
		btcdLog.Fatalf("security init failed: %v", err)
	}


	// The config file is already created if it did not exist and the log
	// file has already been opened by now so we only need to allow
	// creating rpc cert and key files if they don't exist.
	unveilx(cfg.RPCKey, "rwc")
	unveilx(cfg.RPCCert, "rwc")
	unveilx(cfg.DataDir, "rwc")

	// drop unveil and tty
	pledgex("stdio rpath wpath cpath flock dns inet")

	devXAP, err := devXAPCombinedRPCTestConfig(activeNetParams.Params)
	if err != nil {
		return err
	}
	// Create server and start it.
	server, err := newServer(cfg.Listeners, cfg.AgentBlacklist,
		cfg.AgentWhitelist, cfg.AddPeers, db, activeNetParams.Params, cfg.DataDir, interrupt, devXAP, devM, nativeMControl)
	if err != nil {
		// TODO: this logging could do with some beautifying.
		btcdLog.Errorf("Unable to start server on %v: %v",
			cfg.Listeners, err)
		return err
	}
	defer func() {
		btcdLog.Infof("Gracefully shutting down the server...")
		server.Stop()
		// Also report a failure from a concurrent or earlier Stop caller.
		if err := server.WaitForShutdown(); err != nil {
			returnErr = errors.Join(returnErr, err)
			return
		}
		srvrLog.Infof("Server shutdown complete")
	}()

	if len(localPubKey) != 0 && strings.EqualFold(hex.EncodeToString(localPubKey), server.miningPubKey) {
		server.dkvsSign = stp.SignMsg
	}
	if server.planLink.enabled() {
		stop, err := server.planLink.start(server)
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, stop()) }()
	}
	server.Start()
	if serverChan != nil {
		serverChan <- server
	}

	// An owned private control ending also ends its isolated child; never
	// fall back to scheduled mining after loss of the controlling fixture.
	var nativeMOutcome <-chan error
	if nativeMControl != nil {
		nativeMOutcome = nativeMControl.outcome()
	}
	select {
	case <-interrupt:
		return nil
	case err := <-server.planLink.failure():
		return err
	case err := <-nativeMOutcome:
		return err
	}
}

// closeBlockDB preserves an earlier failure while still flushing and closing
// the database. Deferred shutdown must not turn a failed final flush into success.
func closeBlockDB(db database.DB, priorErr error) error {
	btcdLog.Infof("Gracefully shutting down the database...")
	if err := db.Close(); err != nil {
		return errors.Join(priorErr, fmt.Errorf("close block database: %w", err))
	}
	return priorErr
}

func getUserInput(scanner *bufio.Scanner, interrupt <-chan struct{}, echo bool) (string, error) {
    inputChan := make(chan string)
    defer close(inputChan)

    go func() {
        if echo {
            if scanner.Scan() {
                inputChan <- scanner.Text()
            }
        } else {
            fmt.Print("") // 保证提示已输出
            // 关闭回显读取
            bytePwd, _ := term.ReadPassword(int(os.Stdin.Fd()))
            inputChan <- string(bytePwd)
        }
    }()

    for {
        select {
        case <-interrupt:
            fmt.Println("\nReceived Ctrl+C. Exiting gracefully...")
            return "", fmt.Errorf("interrupted")
        case input, ok := <-inputChan:
            if !ok {
                return "", fmt.Errorf("input closed")
            }
            return strings.TrimSpace(input), nil
        }
    }
}

func userCreateWallet(scanner *bufio.Scanner, interrupt <-chan struct{}) error {
	for {
		fmt.Print("\nInput password to create your wallet:")
		password, err := getUserInput(scanner, interrupt, false)
		if err != nil {
			return err
		}

		fmt.Print("\nInput your password again to confirm:")
		password2, err := getUserInput(scanner, interrupt, false)
		if err != nil {
			return err
		}
		fmt.Print("\n")
		if password != password2 {
			fmt.Print("password is inconsistent\n")
			continue
		}

		Mnemonic, err := stp.CreateWallet(password)
		if err == nil {
			pubkey, err := stp.GetPubKey()
			if err != nil {
				return err
			}

			fmt.Printf("Wallet created. Record your mnemonic and password carefully. Mnemonic:\n%s\nPubkey:\n%s\n", Mnemonic, hex.EncodeToString(pubkey))

			fmt.Printf("Now app closed and please manually delete all log files to keep your mnemonic word safe.\n")
			os.Exit(0)
		}
		fmt.Printf("CreateWallet failed. %v\n", err)
		return err
	}
}

func userImportWallet(scanner *bufio.Scanner, interrupt <-chan struct{}) error {
	for {
		fmt.Print("\nInput mnemonic to import your wallet:")
		mnemonic, err := getUserInput(scanner, interrupt, true)
		if err != nil {
			return err
		}

		fmt.Print("\nInput password to unlock your wallet:")
		password, err := getUserInput(scanner, interrupt, true)
		if err != nil {
			return err
		}
		fmt.Print("\n")

		err = stp.ImportWallet(mnemonic, password)
		if err == nil {
			pubkey, err := stp.GetPubKey()
			if err != nil {
				return err
			}

			fmt.Printf("Wallet imported. Pubkey:\n%s\n", hex.EncodeToString(pubkey))
			fmt.Printf("Now app closed and please manually delete all log files to keep your mnemonic word safe.\n")
			os.Exit(0)
		}
		fmt.Printf("ImportWallet failed %v, try again\n", err)
	}
}

// 启动交互模式
func walletInterAction(interrupt <-chan struct{}) error {

	if handled, err := unlockRPCTestWallet(); handled {
		return err
	}

	scanner := bufio.NewScanner(os.Stdin)
	if stp.IsWalletExists() {
		for {
			fmt.Print("\nInput password to unlock your wallet:")
			input, err := getUserInput(scanner, interrupt, false)
			if err != nil {
				return err
			}
			fmt.Print("\n")
			err = stp.UnlockWallet(input)
			if err == nil {
				fmt.Print("unlocked.\n")
				return nil
			}
			fmt.Printf("UnlockWallet failed %v, try again\n", err)
		}
	} else {
		fmt.Print("Choice how to create your wallet:\n1. Create new wallet\n2. Import wallet\nYour choice:")
		choice, err := getUserInput(scanner, interrupt, true)
		if err != nil {
			return err
		}
		if choice == "1" {
			return userCreateWallet(scanner, interrupt)
		} else if choice == "2" {
			return userImportWallet(scanner, interrupt)
		} else {
			fmt.Print("invalid choice\n")
			return nil
		}
	}
}

// dbPath returns the path to the block database given a database type.
func blockDbPath(dbType string) string {
	// The database name is based on the database type.
	dbName := blockDbNamePrefix + "_" + dbType
	if dbType == "sqlite" {
		dbName = dbName + ".db"
	}
	dbPath := filepath.Join(cfg.DataDir, dbName)
	return dbPath
}

// warnMultipleDBs shows a warning if multiple block database types are detected.
// This is not a situation most users want.  It is handy for development however
// to support multiple side-by-side databases.
func warnMultipleDBs() {
	// This is intentionally not using the known db types which depend
	// on the database types compiled into the binary since we want to
	// detect legacy db types as well.
	dbTypes := []string{"ffldb", "leveldb", "sqlite"}
	duplicateDbPaths := make([]string, 0, len(dbTypes)-1)
	for _, dbType := range dbTypes {
		if dbType == cfg.DbType {
			continue
		}

		// Store db path as a duplicate db if it exists.
		dbPath := blockDbPath(dbType)
		if fileExists(dbPath) {
			duplicateDbPaths = append(duplicateDbPaths, dbPath)
		}
	}

	// Warn if there are extra databases.
	if len(duplicateDbPaths) > 0 {
		selectedDbPath := blockDbPath(cfg.DbType)
		btcdLog.Warnf("WARNING: There are multiple block chain databases "+
			"using different database types.\nYou probably don't "+
			"want to waste disk space by having more than one.\n"+
			"Your current database is located at [%v].\nThe "+
			"additional database is located at %v", selectedDbPath,
			duplicateDbPaths)
	}
}

// loadBlockDB loads (or creates when needed) the block database taking into
// account the selected database backend and returns a handle to it.  It also
// contains additional logic such warning the user if there are multiple
// databases which consume space on the file system.
func loadBlockDB() (database.DB, error) {
	// The memdb backend does not have a file path associated with it, so
	// handle it uniquely.  We also don't want to worry about the multiple
	// database type warnings when running with the memory database.
	if cfg.DbType == "memdb" {
		btcdLog.Infof("Creating block database in memory.")
		db, err := database.Create(cfg.DbType)
		if err != nil {
			return nil, err
		}
		return db, nil
	}

	warnMultipleDBs()

	// The database name is based on the database type.
	dbPath := blockDbPath(cfg.DbType)

	btcdLog.Infof("Loading block database from '%s'", dbPath)
	db, err := database.Open(cfg.DbType, dbPath, activeNetParams.Net)
	if err != nil {
		// Return the error if it's not because the database doesn't
		// exist.
		if dbErr, ok := err.(database.Error); !ok || dbErr.ErrorCode !=
			database.ErrDbDoesNotExist {

			return nil, err
		}

		// Create the db if it does not exist.
		err = os.MkdirAll(cfg.DataDir, 0700)
		if err != nil {
			return nil, err
		}
		db, err = database.Create(cfg.DbType, dbPath, activeNetParams.Net)
		if err != nil {
			return nil, err
		}
	}

	btcdLog.Info("Block database loaded")
	return db, nil
}

func unveilx(path string, perms string) {
	err := ossec.Unveil(path, perms)
	if err != nil {
		fmt.Fprintf(os.Stderr, "unveil failed: %v\n", err)
		os.Exit(1)
	}
}

func pledgex(promises string) {
	err := ossec.PledgePromises(promises)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pledge failed: %v\n", err)
		os.Exit(1)
	}
}

func init() {
	pledgex("unveil stdio id rpath wpath cpath flock dns inet tty")
}

func main() {
	// If GOGC is not explicitly set, override GC percent.
	if os.Getenv("GOGC") == "" {
		// Block and transaction processing can cause bursty allocations.  This
		// limits the garbage collector from excessively overallocating during
		// bursts.  This value was arrived at with the help of profiling live
		// usage.
		debug.SetGCPercent(10)
	}

	// Up some limits.
	if err := limits.SetLimits(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to set limits: %v\n", err)
		os.Exit(1)
	}

	// Call serviceMain on Windows to handle running as a service.  When
	// the return isService flag is true, exit now since we ran as a
	// service.  Otherwise, just fall through to normal operation.
	if runtime.GOOS == "windows" {
		isService, err := winServiceMain()
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		if isService {
			os.Exit(0)
		}
	}

	// Work around defer not working after os.Exit()
	if err := btcdMain(nil); err != nil {
		os.Exit(1)
	}
}
