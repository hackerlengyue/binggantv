package i18n

import "maps"

func mergeInto(dst map[string]string, parts ...map[string]string) {
	for _, part := range parts {
		maps.Copy(dst, part)
	}
}

func init() {
	mergeInto(dictEn, dictEnExtra1, dictEnExtra2, dictEnExtra3, dictEnExtra4, dictEnRound58, dictEnRound59, dictEnRound60, dictEnRound61)
	mergeInto(dictZhHant, dictZhHantExtra1, dictZhHantExtra2, dictZhHantExtra3, dictZhHantExtra4, dictZhHantRound58, dictZhHantRound59, dictZhHantRound60, dictZhHantRound61)
}
