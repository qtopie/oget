package oget

import (
	"context"
	"log"
	"net"

	"github.com/spf13/viper"
)

var (
	Version = "dev"
	Commit  = "none"
)

// Config represents the global configuration of oget.
type Config struct {
	Concurrency        int    `mapstructure:"concurrency"`
	MaxConcurrency     int    `mapstructure:"max_concurrency"`
	AutoTune           bool   `mapstructure:"autotune"`        // Enable dynamic bandwidth detection
	StorageType        string `mapstructure:"storage_type"`    // "file", "db", "uring"
	StateStoreType     string `mapstructure:"state_store_type"` // "json", "bolt", "redis"
	ManifestPath       string `mapstructure:"manifest_path"`   // Path to save .oget state files
	OutputDir          string // Directory to write downloaded files (default: ".")
	ProxyURL           string `mapstructure:"proxy_url"`       // e.g., "http://localhost:8080"
	Timeout            int    `mapstructure:"timeout"`         // Timeout for network operations in seconds
	Verbose            bool   `mapstructure:"verbose"`         // Enable detailed logging
	TaskBatchSize      int    `mapstructure:"task_batch_size"` // Number of tasks to submit at once
	SeedingDuration    int    `mapstructure:"seeding_duration"` // Duration to seed magnet links in seconds after download
	TrackerURLs        []string `mapstructure:"tracker_urls"`      // URLs to fetch tracker lists from
	MagnetProbeTimeout int      `mapstructure:"magnet_probe_timeout"` // Timeout for finding magnet metadata in seconds
	Checksum           bool     `mapstructure:"checksum"`             // Enable per-chunk SHA-256 checksum verification
	DNS                string            `mapstructure:"dns"`                  // Custom DNS server for HTTP & BT resolution (e.g. "8.8.8.8:53")
	Resolve            map[string][]string `mapstructure:"resolve"`            // Static host[:port] -> candidate IPs mapping
	BestIP             bool              `mapstructure:"best_ip"`              // Probe candidate IPs concurrently and pick lowest TCP RTT
	FFmpegPath         string            `mapstructure:"ffmpeg_path"`          // Custom path to ffmpeg binary
	Headers            map[string]string `mapstructure:"headers"`              // Custom HTTP headers to pass to requests/ffmpeg
	HFMirror           string            `mapstructure:"hf_mirror"`            // HuggingFace mirror endpoint (e.g. "https://hf-mirror.com")
	HFToken            string            `mapstructure:"hf_token"`             // HuggingFace access token
	DialContext        func(ctx context.Context, network, addr string) (net.Conn, error) `mapstructure:"-"` // Optional custom dialer/DNS hook
}

// DefaultConfig returns a configuration with default values.
func DefaultConfig() *Config {
	return &Config{
		Concurrency:        8, // Start small if autotune is on
		MaxConcurrency:     128,
		AutoTune:           true,
		StorageType:        "file",
		StateStoreType:     "json",
		ManifestPath:       ".",
		ProxyURL:           "",
		Timeout:            30,
		Verbose:            false,
		DNS:                "",
		FFmpegPath:         "",
		Headers:            make(map[string]string),
		HFMirror:           "",
		HFToken:            "",
		TaskBatchSize:      100,
		SeedingDuration:    30,
		TrackerURLs: []string{
			"https://raw.githubusercontent.com/ngosang/trackerslist/master/trackers_all.txt",
			"https://raw.githubusercontent.com/adysec/tracker/main/trackers_all.txt",
		},
		MagnetProbeTimeout: 60,
		Checksum:           false,
	}
}

// LoadConfig initializes Viper and loads configuration from file or env.
func LoadConfig(configPath string) (*Config, error) {
	v := viper.New()
	v.SetConfigName("oget") // name of config file (without extension)
	v.SetConfigType("json") // or "yaml", "toml"
	v.AddConfigPath(".")    // optionally look for config in the working directory
	if configPath != "" {
		v.SetConfigFile(configPath)
	}

	// Set defaults
	v.SetDefault("concurrency", 8)
	v.SetDefault("max_concurrency", 128)
	v.SetDefault("autotune", true)
	v.SetDefault("storage_type", "file")
	v.SetDefault("state_store_type", "json")
	v.SetDefault("manifest_path", ".")
	v.SetDefault("proxy_url", "")
	v.SetDefault("timeout", 30)
	v.SetDefault("task_batch_size", 100)
	v.SetDefault("seeding_duration", 30)
	v.SetDefault("tracker_urls", []string{
		"https://raw.githubusercontent.com/ngosang/trackerslist/master/trackers_all.txt",
		"https://raw.githubusercontent.com/adysec/tracker/main/trackers_all.txt",
	})
	v.SetDefault("magnet_probe_timeout", 60)
	v.SetDefault("checksum", false)

	v.AutomaticEnv() // Read from environment variables

	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, err
		}
		log.Println("Config file not found, using defaults")
	}

	var config Config
	if err := v.Unmarshal(&config); err != nil {
		return nil, err
	}

	return &config, nil
}
