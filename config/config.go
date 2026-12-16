package config

import (
	"os"
	"path/filepath"
	"time"

	"github.com/fumin/jiami/config/backendconfig"
	"github.com/fumin/jiami/util"
	"github.com/pkg/errors"
)

const Onion = "fnhgjn2uta55vmpgsvquatn6daar7ppjke6viqoerbff5ifibgd6o4qd.onion"

type Secret struct {
	Password util.Secret[string]
}

type Config struct {
	Secret Secret

	Addr string
	Root string
	DB   string
	XMR  string

	ETH     string
	ETHAddr string

	VMRoot             string
	VMRam              uint64
	VMMaxNum           int
	VMUsageGranularity time.Duration
	VMKillOnClose      bool
}

func Prod() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, errors.Wrap(err, "")
	}
	projDir := filepath.Join(home, "var/jiami")

	secret, err := readSecret(filepath.Join(projDir, "secret"))
	if err != nil {
		return Config{}, errors.Wrap(err, "")
	}
	cfg := Config{
		Secret:  secret,
		Addr:    ":28877",
		Root:    filepath.Join(projDir, "data"),
		XMR:     "127.0.0.1:28088",
		ETH:     "https://ethereum-rpc.publicnode.com",
		ETHAddr: "0xe1e396d1c74a7367C1BA58060bcA573AB3619aA1",

		VMRam:              1024 << 20,
		VMMaxNum:           4,
		VMUsageGranularity: time.Hour,
	}
	cfg.DB = filepath.Join(cfg.Root, "sqlite.db")
	cfg.VMRoot = filepath.Join(cfg.Root, "ubuntu-24.04")
	return cfg, nil
}

func Dev() (Config, error) {
	// runsc needs absolute paths.
	root, err := filepath.Abs("../data")
	if err != nil {
		return Config{}, errors.Wrap(err, "")
	}
	secret, err := readSecret(filepath.Join(root, "secret"))
	if err != nil {
		return Config{}, errors.Wrap(err, "")
	}
	cfg := Config{
		Secret:             secret,
		Addr:               ":28877",
		Root:               root,
		XMR:                "127.0.0.1:28088",
		ETH:                "http://" + backendconfig.Default.Geth,
		ETHAddr:            "0x1111111111111111111111111111111111111111",
		VMRam:              64 << 20,
		VMMaxNum:           2,
		VMUsageGranularity: time.Hour,
	}
	cfg.DB = filepath.Join(cfg.Root, "sqlite.db")
	cfg.VMRoot = filepath.Join(cfg.Root, "ubuntu-24.04")
	return cfg, nil
}

func readSecret(fpath string) (Secret, error) {
	f, err := os.Open(fpath)
	if err != nil {
		return Secret{}, errors.Wrap(err, "")
	}
	defer f.Close()

	var s Secret
	if err := util.ParseEnv(&s, f); err != nil {
		return Secret{}, errors.Wrap(err, "")
	}

	if s.Password.Reveal() == "" {
		return Secret{}, errors.Errorf("secret not set")
	}
	return s, nil
}
