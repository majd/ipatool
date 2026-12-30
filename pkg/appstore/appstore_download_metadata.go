package appstore

import (
	"cmp"
	"maps"
	"strconv"
	"time"
)

const downloadInfoKey = "com.apple.iTunesStore.downloadInfo"

func copyMetadata(value any) map[string]any {
	fields, _ := value.(map[string]any)
	result := make(map[string]any, len(fields))
	maps.Copy(result, fields)

	return result
}

func (item downloadItemResult) metadataForApp(app App) map[string]any {
	metadata := copyMetadata(item.Metadata)

	if raw, ok := metadata["itemId"].(string); ok {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
			metadata["itemId"] = id
		} else if app.ID > 0 {
			metadata["itemId"] = app.ID
		}
	} else if metadata["itemId"] == nil && app.ID > 0 {
		metadata["itemId"] = app.ID
	}

	// The Store can return purchaseDate alongside the item's metadata.
	info, _ := metadata[downloadInfoKey].(map[string]any)
	for _, value := range []any{metadata["purchaseDate"], info["purchaseDate"], item.PurchaseDate, app.PurchaseDate} {
		date, _ := value.(time.Time)
		if raw, ok := value.(string); ok {
			date, _ = time.Parse(time.RFC3339, raw)
		}

		if !date.IsZero() {
			metadata["purchaseDate"] = date.UTC()

			break
		}
	}

	return metadata
}

func metadataWithAccount(metadata map[string]any, acc Account) map[string]any {
	if metadata == nil {
		metadata = make(map[string]any)
	}

	downloadInfo := copyMetadata(metadata[downloadInfoKey])
	accountInfo := copyMetadata(downloadInfo["accountInfo"])

	// Family purchases may have distinct purchaser and downloader IDs. Fill
	// missing fields from the other dictionary before using account defaults.
	fill := func(key, field string, fallback any) {
		value := cmp.Or(accountInfo[field], metadata[key], fallback)
		if value == nil {
			return
		}

		if metadata[key] == nil {
			metadata[key] = value
		}

		if accountInfo[field] == nil {
			accountInfo[field] = value
		}
	}

	if acc.Email != "" && metadata["apple-id"] == nil {
		metadata["apple-id"] = acc.Email
	}

	fill("appleId", "AppleID", metadata["apple-id"])
	fill("userName", "UserName", metadata["apple-id"])

	if acc.StoreFront != "" && accountInfo["AccountStoreFront"] == nil {
		accountInfo["AccountStoreFront"] = acc.StoreFront
	}

	if acc.AltDSID != "" && accountInfo["AltDSID"] == nil {
		accountInfo["AltDSID"] = acc.AltDSID
	}

	var dsid any
	if id, err := strconv.ParseUint(acc.DirectoryServicesID, 10, 64); err == nil && id > 0 {
		dsid = id
	}

	fill("DSPersonID", "DSPersonID", dsid)
	fill("downloader-id", "DownloaderID", dsid)
	fill("purchaser-id", "PurchaserID", dsid)

	if len(accountInfo) > 0 {
		downloadInfo["accountInfo"] = accountInfo
	}

	if date, ok := metadata["purchaseDate"].(time.Time); ok && downloadInfo["purchaseDate"] == nil {
		downloadInfo["purchaseDate"] = date.Format(time.RFC3339Nano)
	}

	if len(downloadInfo) > 0 {
		metadata[downloadInfoKey] = downloadInfo
	}

	return metadata
}
