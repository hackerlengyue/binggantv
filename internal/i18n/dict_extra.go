package i18n

// The base dictionaries live in i18n.go; these extra maps add the full
// APTV UI surface (settings, modals, player, scanner, browser, split screen...).
var dictEnExtra = mergeDictMaps(dictEnExtra1, dictEnExtra2, dictEnExtra3, dictEnExtra4, dictEnRound58, dictEnRound59, dictEnRound60, dictEnRound61)

var dictZhHantExtra = mergeDictMaps(dictZhHantExtra1, dictZhHantExtra2, dictZhHantExtra3, dictZhHantExtra4, dictZhHantRound58, dictZhHantRound59, dictZhHantRound60, dictZhHantRound61)

func mergeDictMaps(parts ...map[string]string) map[string]string {
	out := make(map[string]string)
	for _, part := range parts {
		for k, v := range part {
			out[k] = v
		}
	}
	return out
}

func init() {
	for k, v := range dictEnExtra {
		dictEn[k] = v
	}
	for k, v := range dictZhHantExtra {
		dictZhHant[k] = v
	}
	dictZhHK = buildZhHK()
}
