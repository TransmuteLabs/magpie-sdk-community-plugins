package devin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"strconv"
	"strings"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/outbound"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	cliProfileCredentialPath = ".local/share/" + cliCredentialsFile
	cliProfileArchivePath    = ".local/share/" + cliCredentialsArchive
	cliProfileCredentialMode = 0o600
	cliProfileKeyPrefix      = "sk-magpie-devin-cli-"
	cliProfilePortalMount    = "/agent/devin-native/native"
)

type cliProfileSnapshots struct {
	Stock   sdk.ActionSettingFile
	Archive sdk.ActionSettingFile
}

// cliProfileFiles plans both paths under one host action. owned is nil
// on first connect. Keep previous and the last applied pair host-private
// and check both current snapshots again before applying any plan.
func cliProfileFiles(current, previous cliProfileSnapshots, owned *cliProfileSnapshots, connect bool, endpoint, clientKey string) ([]sdk.FileChange, error) {
	if !current.valid() {
		return nil, errors.New("the Devin CLI profile snapshots are unavailable or invalid")
	}
	files := []sdk.FileChange{}
	if owned == nil {
		if !connect {
			return files, nil
		}
		if current.Archive.Exists {
			return nil, errors.New("the Devin CLI credentials archive already exists without an owned binding")
		}
		if current.Stock.Exists {
			fields, parsed := parseCLICredentials(string(current.Stock.Body))
			key := fields["windsurf_api_key"]
			if !parsed || strings.HasPrefix(key, cliProfileKeyPrefix) || (outbound.Credentials{Key: key}).Validate() != nil {
				return nil, errors.New("the original Devin CLI credentials are not a supported stock profile")
			}
		}
	} else {
		fields, parsed := parseCLICredentials(string(owned.Stock.Body))
		if !owned.valid() || !owned.Stock.Exists || owned.Stock.Mode != cliProfileCredentialMode ||
			!parsed || !markedCLIProfile(fields) ||
			!previous.valid() || previous.Archive.Exists ||
			owned.Archive.Exists != previous.Stock.Exists ||
			owned.Archive.Exists && (owned.Archive.Mode != cliProfileCredentialMode || !bytes.Equal(owned.Archive.Body, previous.Stock.Body)) {
			return nil, errors.New("the original or applied Devin CLI profile snapshots are unavailable or invalid")
		}
		if !sameCLIProfileFile(current.Stock, owned.Stock) || !sameCLIProfileFile(current.Archive, owned.Archive) {
			return nil, errors.New("the Devin CLI profile changed since Magpie wrote it")
		}
	}
	stock := sdk.FileChange{Path: current.Stock.Path, BeforeHash: current.Stock.BeforeHash}
	archive := sdk.FileChange{Path: current.Archive.Path, BeforeHash: current.Archive.BeforeHash}
	if !connect {
		if previous.Stock.Exists {
			stock.Body, stock.Mode = bytes.Clone(previous.Stock.Body), previous.Stock.Mode
		} else {
			stock.Remove = true
		}
		files = append(files, stock)
		if current.Archive.Exists {
			archive.Remove = true
			files = append(files, archive)
		}
		return files, nil
	}

	body, err := cliProfileCredentials(endpoint, clientKey)
	if err != nil {
		return nil, err
	}
	if owned != nil && bytes.Equal(current.Stock.Body, body) {
		return files, nil
	}
	stock.Body, stock.Mode = body, cliProfileCredentialMode
	files = append(files, stock)
	if owned == nil && current.Stock.Exists {
		archive.Body, archive.Mode = bytes.Clone(current.Stock.Body), cliProfileCredentialMode
		files = append(files, archive)
	}
	return files, nil
}

func cliProfileSettings(files []sdk.ActionSettingFile) (cliProfileSnapshots, error) {
	var snapshots cliProfileSnapshots
	for _, file := range files {
		var target *sdk.ActionSettingFile
		switch file.Path {
		case cliProfileCredentialPath:
			target = &snapshots.Stock
		case cliProfileArchivePath:
			target = &snapshots.Archive
		default:
			return cliProfileSnapshots{}, errors.New("unexpected Devin CLI profile snapshot")
		}
		if target.Path != "" {
			return cliProfileSnapshots{}, errors.New("duplicate Devin CLI profile snapshot")
		}
		*target = file
	}
	if !snapshots.valid() {
		return cliProfileSnapshots{}, errors.New("the Devin CLI profile snapshots are unavailable or invalid")
	}
	return snapshots, nil
}

func (files cliProfileSnapshots) valid() bool {
	return validCLIProfileSnapshot(files.Stock, cliProfileCredentialPath) &&
		validCLIProfileSnapshot(files.Archive, cliProfileArchivePath)
}

func sameCLIProfileFile(current, owned sdk.ActionSettingFile) bool {
	return current.Exists == owned.Exists && current.Mode == owned.Mode && bytes.Equal(current.Body, owned.Body)
}

func validCLIProfileSnapshot(file sdk.ActionSettingFile, path string) bool {
	if file.Path != path || len(file.Body) > cliCredentialsMax {
		return false
	}
	if !file.Exists {
		return file.BeforeHash == sdk.MissingActionHash && file.Mode == 0 && len(file.Body) == 0
	}
	// FileChange.Mode uses zero to mean the host's default. Reject a mode
	// it cannot restore exactly before replacing the original.
	if file.Mode == 0 || file.Mode&^uint32(0o777) != 0 {
		return false
	}
	sum := sha256.Sum256(file.Body)
	return file.BeforeHash == hex.EncodeToString(sum[:])
}

func cliProfileEndpoint(endpoint string) bool {
	origin, mounted := strings.CutSuffix(endpoint, cliProfilePortalMount)
	if !mounted {
		return false
	}
	address, err := netip.ParseAddrPort(strings.TrimPrefix(origin, "http://"))
	return desktopGatewayOrigin(origin) && err == nil && address.Addr().IsLoopback()
}

func cliProfileKey(key string) bool {
	suffix, marked := strings.CutPrefix(key, cliProfileKeyPrefix)
	return marked && len(suffix) >= 24 && len(key) <= 256 &&
		strings.Trim(suffix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == ""
}

func markedCLIProfile(fields map[string]string) bool {
	endpoint := fields["api_server_url"]
	return len(fields) == 4 && cliProfileKey(fields["windsurf_api_key"]) && cliProfileEndpoint(endpoint) &&
		fields["devin_webapp_host"] == endpoint && fields["devin_api_url"] == endpoint
}

func cliProfileCredentials(endpoint, clientKey string) ([]byte, error) {
	if !cliProfileEndpoint(endpoint) {
		return nil, errors.New("Devin CLI routing requires the fixed Magpie portal mount on a numeric HTTP loopback port")
	}
	if !cliProfileKey(clientKey) {
		return nil, errors.New("Devin CLI routing requires a dedicated marked portal client key")
	}
	value := strconv.Quote(endpoint)
	return []byte("windsurf_api_key = " + strconv.Quote(clientKey) + "\n" +
		"api_server_url = " + value + "\n" +
		"devin_webapp_host = " + value + "\n" +
		"devin_api_url = " + value + "\n"), nil
}

// The archive is only for the official vendor. Customized live CLI
// origins continue to use the ordinary selected-server path.
func officialCLIArchive(body []byte) (outbound.Credentials, error) {
	fields, ok := parseCLICredentials(string(body))
	if !ok {
		return outbound.Credentials{}, cliCredentialsUnavailable()
	}
	return cliVendorCredentials(fields, outbound.DefaultServer)
}
