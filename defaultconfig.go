package main

import "strings"

func defaultConfig() string {
	return strings.Trim(`
[GENERAL]
# Target for handling nzb files - EXECUTE, SABNZBD, NZBGET or SYNOLOGYDLS
# Multiple targets can be separated by commas, e.g. "EXECUTE,SABNZBD"
target = "EXECUTE"
# Let the monkey choose a category. Values are: off, auto, manual, default
# If set to "default", the program will use the category specified for each target.
# If set to "manual", the user will be prompted to choose a category. Only works for targets that have categories (i.e., SABNZBD, NZBGET).
# If set to "auto" the program will automatically choose a category based on the defined rules in section CATEGORIZER.
# If set to "off", the program will not categorize NZBs.
categorize = "off"
# Seconds to wait befor ending/closing the window after success
success_wait_time = 3
# Seconds to wait befor ending/closing the window after an error
error_wait_time = 10
# Write debug log (macOS: ~/Library/Logs/nzb-monkey-go.log, Linux: /tmp/nzb-monkey-go.log, Windows: same directory as nzb-monkey-go)
# CAUTION: If debug logging is enabled, the log file contains all NZBLNK information, including passwords where specified, as well as the URLs accessed.
# These URLs may contain sensitive information such as usernames, passwords and/or API keys.
# Inspect the debug log and remove any sensitive information before sharing it with third parties.
debug = false

[EXECUTE]
# Extend password to filename {{password}}
passtofile = true
# Copy password to clipboard
passtoclipboard = false
# Path to save nzb files
# Either an absolute path or a path relative to the user's home directory
nzbsavepath = "./Downloads/nzb"
# Use category subfolders
# Only used if "categorize" is set to "auto" in the GENERAL section
category_folder = false
# Don't execute default programm for .nzb
dontexecute = true
# Save nzb files as compressed zip files
save_as_zip = false
# Delete old NZB files from nzbsavepath
clean_up_enable = false
# NZB files older than x days will be deleted
clean_up_max_age = 2

[SABNZBD]
# SABnzbd Hostname
host = "localhost"
# SABnzbd Port
port = 8080
# Use https
ssl = false
# skip SSL security checks (e.g. for self signed certificates)
skip_check = false
# NZB Key
nzbkey = ""
# Basic Auth Username
basicauth_username = ""
# Basic Auth Password
basicauth_password = ""
# Basepath
basepath = ""
# Default Category used if "categorize" is set to "default" in the GENERAL section
category = ""
# Add the nzb paused to the queue
addpaused = false
# Add compression on upload, either "none" or "zip"
compression = "none"
# Timeout in seconds for the connection (default = 30)
timeout = 30
# Path to a sabnzbd.ini file to import settings from; all enabled servers
# (in priority order, used as fallbacks by the direct search) and the API
# key/host settings are read from it (default = "", disabled)
ini = ""
# Use the usenet server credentials from sabnzbd.ini for the direct search
# (only fills values that are not configured in DIRECTSEARCH, default = true)
use_server_credentials = true

[SERVE]
# Listen address for the web service started with --serve
# Use a loopback address unless the service shares a protected network
# namespace with its target (default = "127.0.0.1:8085")
listen = "127.0.0.1:8085"
# Optional static access token; when set it must be sent as bearer token or
# entered on the login page (default = "")
token = ""
# Reuse the SABnzbd web interface authentication: when SABnzbd has a login
# page, the service shows a login form and verifies credentials against
# SABnzbd (default = true)
sabnzbd_auth = true
# Pause the SABnzbd queue while a direct search is running so the shared
# usenet connection limit is not exceeded (default = true)
sabnzbd_pause = true

[NZBGET]
# NZBGet Host
host = "localhost"
# NZBGet Port
port = 6789
# Use https
ssl = false
# skip SSL security checks (e.g. for self signed certificates)
skip_check = false
# NZBGet Username
user = ""
# NZBGet Password
pass = ""
# Basepath
basepath = ""
# Default Category used if "categorize" is set to "default" in the GENERAL section
category = ""
# Add the nzb paused to the queue
addpaused = false
# Timeout in seconds for the connection (default = 30)
timeout = 30

[SYNOLOGYDLS]
# Downloadstation Host
host = "localhost"
# Downloadstation Port
port = 5000
# Use https
ssl = false
# skip SSL security checks (e.g. for self signed certificates)
skip_check = false
# Downloadstation Username
user = ""
# Downloadstation Password
pass = ""
# Basepath
basepath = ""
# Timeout in seconds for the connection (default = 30)
timeout = 30

[NZBCheck]
# Don't skip failed nzb
skip_failed = true
# Max missing failed segments
max_missing_segments_percent = 1
# Max missing failed files
max_missing_files = 1
# Use always all Searchengines to find the best NZB but stop once a NZB with 100% completeness has been found.
best_nzb = true

[CATEGORIZER]
# Only used if "categorize" is set to "auto" in the GENERAL section
# The keys represent the category names and the values are the regex patterns to match NZB titles against
# Please uncomment the following lines
# series = "(s\d+e\d+|s\d+ complete)"
# movies = "(x264|xvid|bluray|720p|1080p|untouched)"

[SEARCHENGINES]
# Set values between 0-9
# 0 = disabled; 1-9 = enabled; 1-9 are also the order in which the search engines are used
# More than 1 server with the same order number is allowed
# Enable NZBIndex
nzbindex = 1
# Enable NZBKing
nzbking = 2
# Enable Binsearch
binsearch = 3
# Enable Easynews Search (settings for the Easynews search required)
easynews = 4
# Enable nzb direct search (settings for the nzb direct search required)
directsearch = 5
# Additional indexers supporting the Newznab API can be enabled here by
# using the name defined in the NEWZNAB section below, e.g.:
# drunkenslug = 6

# Settings for Newznab compatible indexers (host,apikey - one per line)
# Most modern indexers provide a Newznab API (e.g. DrunkenSlug, NZBGeek,
# NZBPlanet, abNZB, altHUB, Usenet Crawler); register an account there and
# copy the API key from your profile
# [NEWZNAB]
# drunkenslug = "https://api.drunkenslug.com,YOUR_API_KEY"
# nzbgeek = "https://api.nzbgeek.info,YOUR_API_KEY"

# Settings for NZBKing
# Create a free account through the sign-in page on nzbking.com
[NZBKING]
# Your NZBKing username
username = ""
# Your NZBKing password
password = ""

# Settings for the Easynews search
[EASYNEWS]
# Your Easynews username
username = ""
# Your Easynews password
password = ""
# Only search in subject instead of using keyword search
# (may be more accurate in some cases but will not find "obfuscated" uploads, default = false)
subject_search_only = false
# Use oldest result instead of newest result (default = false)
oldest_result = false

# Settings for the NZBKing search
[NZBKING]
# Your NZBKing user name
username = ""
# Your NZBKing password
password = ""

# Settings for the nzb direct search
[DIRECTSEARCH]
# Your usenet server host name
host = "news-eu.newshosting.com"
# Your usenet server port number
port = 119
# Use SSL
ssl = false
# skip SSL security checks (e.g. for self signed certificates)
skip_check = true
# Your usenet account username
username = ""
# Your usenet account password
password = ""
# Number of connections to use for the overview requests (default = 20)
connections = 20
# Number of hours to search backward from the provided date (default = 12)
hours = 12
# Number of hours to search forward from the provided date (default = 12)
forward_hours = 12
# Number of articles to read per overview request (default = 20000)
step = 20000
# Timeout in seconds for overview requests (default = 5)
overview_timeout = 5
# Number of retries for overview requests (default = 3)
overview_retries = 3
# Skip direct search when using best_nzb and a good NZB file has already been found
skip = true
# Search only in the first group if several groups are provided
# (the chance to get different results in different groups is virtually 0)
first_group_only = false
# Use ANSI codes for progress bar output
use_ansi_codes = true
# Show counter for progress bar
show_counter = true
# Only allow one instance of the direct search to run at the same time
# (prevents too many connection errors if more than one search is started at the same time)
one_instance_only = true
# Step size of the boundaries scanner for finding the first and last message (default = 500)
boundaries_scanner_step = 500
# Tolerance in seconds for the boundaries scanner to consider a date close enough to the target (default = 30)
boundaries_scanner_tolerance = 30
# Use the fast subject-first direct search: locate the search window by date,
# scan article subjects outward from the NZBLNK date, and fetch full overview
# data only for matching articles (default = false; false keeps the classic
# overview scanner)
fast_scan = false
# Stop the fast scan in a group once the matched subjects form a complete post
# (default = true, only used with fast_scan = true)
stop_when_complete = true
# Request NNTP data compressed when supported. With fast_scan this uses
# XFEATURE COMPRESS GZIP; with the cached overview scanner this uses XZVER
# (default = true, automatically falls back if unsupported)
compression = true
# Cache downloaded message overviews locally and serve already scanned message ranges
# from the cache instead of the usenet server (default = false)
cache = false
# Path of the overview cache directory (default = system cache dir, e.g. ~/.cache/nzb-monkey-go)
cache_path = ""
# Maximum size of the overview cache in MB (default = 500); oldest entries are removed first
# (applies to the local backend only)
cache_size = 500
# Cache backend: "local" (default) or "s3" for S3-compatible object storage
cache_backend = "local"
# Hours after publication when a cached block expires and is re-fetched
# (default = 0 = never expire)
cache_ttl = 0
# S3 endpoint override for S3-compatible storage (e.g. garage, seaweedfs);
# empty means the AWS default endpoint for the region
cache_s3_endpoint = ""
# S3 region (default = us-east-1; garage often uses "garage")
cache_s3_region = "us-east-1"
# S3 bucket for the cache (required for cache_backend = "s3")
cache_s3_bucket = ""
# Key prefix inside the bucket (default = nzb-monkey-go)
cache_s3_prefix = "nzb-monkey-go"
# S3 credentials - note they are stored in plaintext here; prefer bucket
# policies restricted to this bucket
cache_s3_access_key = ""
cache_s3_secret_key = ""
# Use path-style bucket addressing (required for garage/seaweedfs and most
# S3-compatible storage; AWS S3 also accepts it)
cache_s3_path_style = true
# Remember verified article positions per server/group for the fast date
# lookup (default = true; independent of the overview/result cache)
date_cache = true
# Optional path for the date cache (default = the normal cache base directory,
# subdirectory "datecache")
date_cache_path = ""
# Maximum size of the date cache in MB (default = 1); oldest group files are
# removed first
date_cache_size = 1
`, "\n")
}
