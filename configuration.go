package main

import (
	"fmt"
	"maps"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/ini.v1"
)

type General struct {
	Target            string   `ini:"target"`
	Targets           []string `ini:"-"`
	Categorize        string   `ini:"categorize"`
	Success_wait_time int      `ini:"success_wait_time"`
	Error_wait_time   int      `ini:"error_wait_time"`
	Debug             bool     `ini:"debug"`
}

type Execute struct {
	Passtofile      bool   `ini:"passtofile"`
	Passtoclipboard bool   `ini:"passtoclipboard"`
	Nzbsavepath     string `ini:"nzbsavepath"`
	Category_folder bool   `ini:"category_folder"`
	Dontexecute     bool   `ini:"dontexecute"`
	SaveAsZip       bool   `ini:"save_as_zip"`
	CleanUpEnable   bool   `ini:"clean_up_enable"`
	CleanUpMaxAge   int    `ini:"clean_up_max_age"`
}

type SABnzbd struct {
	Host              string `ini:"host"`
	Port              int    `ini:"port"`
	Ssl               bool   `ini:"ssl"`
	SkipCheck         bool   `ini:"skip_check"`
	Nzbkey            string `ini:"nzbkey"`
	BasicauthUsername string `ini:"basicauth_username"`
	BasicauthPassword string `ini:"basicauth_password"`
	Basepath          string `ini:"basepath"`
	Category          string `ini:"category"`
	Addpaused         bool   `ini:"addpaused"`
	Compression       string `ini:"compression"`
	Timeout           int    `ini:"timeout"`
	Ini               string `ini:"ini"`
	UseServerCreds    bool   `ini:"use_server_credentials"`
}

type Serve struct {
	Listen       string `ini:"listen"`
	Token        string `ini:"token"`
	SabnzbdAuth  bool   `ini:"sabnzbd_auth"`
	SabnzbdPause bool   `ini:"sabnzbd_pause"`
}

type NZBGet struct {
	Host              string `ini:"host"`
	Port              int    `ini:"port"`
	Ssl               bool   `ini:"ssl"`
	SkipCheck         bool   `ini:"skip_check"`
	BasicauthUsername string `ini:"user"`
	BasicauthPassword string `ini:"pass"`
	Basepath          string `ini:"basepath"`
	Category          string `ini:"category"`
	Addpaused         bool   `ini:"addpaused"`
	Timeout           int    `ini:"timeout"`
}

type SynologyDS struct {
	Host              string `ini:"host"`
	Port              int    `ini:"port"`
	Ssl               bool   `ini:"ssl"`
	SkipCheck         bool   `ini:"skip_check"`
	Username          string `ini:"user"`
	Password          string `ini:"pass"`
	BasicauthUsername string
	BasicauthPassword string
	Basepath          string `ini:"basepath"`
	Timeout           int    `ini:"timeout"`
}

type NZBcheck struct {
	SkipFailed                bool    `ini:"skip_failed"`
	MaxMissingSegmentsPercent float64 `ini:"max_missing_segments_percent"`
	MaxMissingFiles           int     `ini:"max_missing_files"`
	BestNZB                   bool    `ini:"best_nzb"`
}

type CategorySettings struct {
	name  string
	regex string
}

type Easynews struct {
	Username          string `ini:"username"`
	Password          string `ini:"password"`
	SubjectSearchOnly bool   `ini:"subject_search_only"`
	OldestResult      bool   `ini:"oldest_result"`
}

type NZBKing struct {
	Username string `ini:"username"`
	Password string `ini:"password"`
}

type DirectSearch struct {
	Host                       string `ini:"host"`
	Port                       int    `ini:"port"`
	SSL                        bool   `ini:"ssl"`
	SkipCheck                  bool   `ini:"skip_check"`
	Username                   string `ini:"username"`
	Password                   string `ini:"password"`
	Connections                int    `ini:"connections"`
	Hours                      int    `ini:"hours"`
	ForwardHours               int    `ini:"forward_hours"`
	Step                       int    `ini:"step"`
	OverviewTimeout            int    `ini:"overview_timeout"`
	OverviewRetries            int    `ini:"overview_retries"`
	Skip                       bool   `ini:"skip"`
	FirstGroupOnly             bool   `ini:"first_group_only"`
	UseANSICodes               bool   `ini:"use_ansi_codes"`
	ShowCounter                bool   `ini:"show_counter"`
	OneInstanceOnly            bool   `ini:"one_instance_only"`
	BoundariesScannerStep      int    `ini:"boundaries_scanner_step"`
	BoundariesScannerTolerance int    `ini:"boundaries_scanner_tolerance"`
	FastScan                   bool   `ini:"fast_scan"`
	StopWhenComplete           bool   `ini:"stop_when_complete"`
	Compression                bool   `ini:"compression"`
	Cache                      bool   `ini:"cache"`
	CachePath                  string `ini:"cache_path"`
	CacheSize                  int    `ini:"cache_size"`
	CacheBackend               string `ini:"cache_backend"`
	CacheTTL                   int    `ini:"cache_ttl"`
	CacheS3Endpoint            string `ini:"cache_s3_endpoint"`
	CacheS3Region              string `ini:"cache_s3_region"`
	CacheS3Bucket              string `ini:"cache_s3_bucket"`
	CacheS3Prefix              string `ini:"cache_s3_prefix"`
	CacheS3AccessKey           string `ini:"cache_s3_access_key"`
	CacheS3SecretKey           string `ini:"cache_s3_secret_key"`
	CacheS3PathStyle           bool   `ini:"cache_s3_path_style"`
	DateCache                  bool   `ini:"date_cache"`
	DateCachePath              string `ini:"date_cache_path"`
	DateCacheSize              int    `ini:"date_cache_size"`
	// Servers lists additional usenet servers in fallback order. It is
	// populated by the sabnzbd.ini import (all enabled servers by priority)
	// and cannot be configured directly; without it the flat fields above
	// form the single server entry.
	Servers []UsenetServer `ini:"-"`
}

// UsenetServer describes one NNTP server used by the direct search.
type UsenetServer struct {
	Name        string
	Host        string
	Port        int
	SSL         bool
	SkipCheck   bool
	Username    string
	Password    string
	Connections int
}

// configuration structure
type Configuration struct {
	General       General            `ini:"GENERAL"`
	Execute       Execute            `ini:"EXECUTE"`
	Sabnzbd       SABnzbd            `ini:"SABNZBD"`
	Nzbget        NZBGet             `ini:"NZBGET"`
	Synologyds    SynologyDS         `ini:"SYNOLOGYDLS"`
	Nzbcheck      NZBcheck           `ini:"NZBCheck"`
	Categories    []CategorySettings `ini:"-"` // will hold the categories regex patterns
	Searchengines []string           `ini:"-"` // will hold the search engines
	Easynews      Easynews           `ini:"EASYNEWS"`
	Nzbking       NZBKing            `ini:"NZBKING"`
	Directsearch  DirectSearch       `ini:"DIRECTSEARCH"`
	Serve         Serve              `ini:"SERVE"`
}

// global configuration variable
var (
	conf           Configuration
	newznabEngines SearchEngines
)

func loadConfig() {

	conf = Configuration{
		Directsearch: DirectSearch{
			SkipCheck:                  true, // must stay aligned with the previous behavior of never verifying the certificate.
			Connections:                20,
			Hours:                      12,
			ForwardHours:               12,
			Step:                       20000,
			OverviewTimeout:            5,
			OverviewRetries:            3,
			Skip:                       true,
			FirstGroupOnly:             false,
			UseANSICodes:               true,
			ShowCounter:                true,
			OneInstanceOnly:            true, // Default must stay aligned with the generated config's one_instance_only value.
			BoundariesScannerStep:      500,
			BoundariesScannerTolerance: 30,
			FastScan:                   false,
			StopWhenComplete:           true,
			Compression:                true,
			Cache:                      false,
			CachePath:                  "",
			CacheSize:                  500,
			CacheBackend:               "local",
			CacheTTL:                   0,
			CacheS3Endpoint:            "",
			CacheS3Region:              "us-east-1",
			CacheS3Bucket:              "",
			CacheS3Prefix:              "nzb-monkey-go",
			CacheS3AccessKey:           "",
			CacheS3SecretKey:           "",
			CacheS3PathStyle:           true,
			DateCache:                  true,
			DateCachePath:              "",
			DateCacheSize:              1,
		},
		Sabnzbd: SABnzbd{
			UseServerCreds: true,
		},
		Serve: Serve{
			Listen:       "127.0.0.1:8085",
			SabnzbdAuth:  true,
			SabnzbdPause: true,
		},
	}

	iniOption := ini.LoadOptions{
		IgnoreInlineComment: true,
	}
	cfg, err := ini.LoadSources(iniOption, confFile)
	if err != nil {
		Log.Error("Unable to load configuration file '%s': %s", confFile, err.Error())
		exit(1)
	}

	err = cfg.MapTo(&conf)
	if err != nil {
		Log.Error("Unable to parse configuration file: %s", err.Error())
		exit(1)
	}
	resetNZBKingSession()

	// fill unset fields from the sabnzbd.ini if configured
	if conf.Sabnzbd.Ini != "" {
		if err := importSabnzbdIni(&conf, conf.Sabnzbd.Ini); err != nil {
			Log.Warn("Failed to import sabnzbd.ini: %s", err.Error())
		}
	}

	// load categories
	if cfg.HasSection("CATEGORIZER") {
		for _, key := range cfg.Section("CATEGORIZER").Keys() {
			conf.Categories = append(conf.Categories, struct {
				name  string
				regex string
			}{name: key.Name(), regex: key.Value()})
		}
	}

	// load searchengines
	searchengines := make(map[string]int)
	if cfg.HasSection("SEARCHENGINES") {
		// register newznab engines from the NEWZNAB section first so they
		// resolve like builtin engines below; also drop engines registered
		// by a previous loadConfig run
		for name := range newznabEngines {
			delete(searchEngines, name)
		}
		newznabEngines = make(SearchEngines)
		if cfg.HasSection("NEWZNAB") {
			for _, key := range cfg.Section("NEWZNAB").Keys() {
				host, apikey, ok := strings.Cut(key.Value(), ",")
				host = strings.TrimSpace(host)
				apikey = strings.TrimSpace(apikey)
				if !ok || host == "" || apikey == "" {
					Log.Warn("Invalid newznab definition for '%s' - expected 'host,apikey'", key.Name())
					continue
				}
				if _, exists := searchEngines[key.Name()]; exists {
					Log.Warn("Ignoring newznab definition '%s' because it conflicts with a builtin searchengine", key.Name())
					continue
				}
				if !strings.Contains(host, "://") {
					host = "https://" + host
				}
				newznabEngines[key.Name()] = SearchEngine{
					name:      "Newznab (" + key.Name() + ")",
					search:    newznabSearch,
					apikey:    apikey,
					searchURL: fmt.Sprintf("%s/api?t=search&q=%%s&apikey=%s", strings.TrimRight(host, "/"), url.QueryEscape(apikey)),
				}
			}
			maps.Copy(searchEngines, newznabEngines)
		}
		for _, key := range cfg.Section("SEARCHENGINES").Keys() {
			if _, ok := searchEngines[key.Name()]; ok {
				value, err := strconv.Atoi(key.Value())
				if err != nil {
					Log.Warn("Unknown value for searchengine '%s' in configuration file: %s", key.Name(), key.Value())
				} else {
					if value != 0 {
						searchengines[key.Name()] = value
					}
				}
			} else {
				if key.Name() == "binsearch_alternative" || key.Name() == "nzbindex_beta" {
					Log.Warn("Searchengine '%s' is no longer available", key.Name())
				} else {
					Log.Warn("Unknown searchengine '%s' in configuration file", key.Name())
				}
			}
		}
		if len(searchengines) == 0 {
			Log.Error("No searchengine set in configuration file")
			exit(1)
		}
		// sort the searchengines
		engines := make([]string, 0, len(searchengines))
		for engine := range searchengines {
			engines = append(engines, engine)
		}
		sort.SliceStable(engines, func(i, j int) bool {
			if searchengines[engines[i]] != searchengines[engines[j]] {
				return searchengines[engines[i]] < searchengines[engines[j]]
			}
			return engines[i] < engines[j]
		})
		// add the searchengines to the config
		conf.Searchengines = engines
	} else {
		Log.Error("No SEARCHENGINES section in configuration file")
		exit(1)
	}

	// check debug parameter
	if !args.Debug {
		args.Debug = conf.General.Debug
	}

	// check target parameter
	for target := range strings.SplitSeq(conf.General.Target, ",") {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}
		if _, ok := targets[target]; ok {
			conf.General.Targets = append(conf.General.Targets, target)
		} else {
			Log.Warn("Undefined target '%s'", target)
		}
	}
	if len(conf.General.Targets) == 0 {
		Log.Error("Configuration error: no valid targets")
		exit(1)
	}
}
