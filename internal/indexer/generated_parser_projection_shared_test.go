package indexer

func generatedParserTestSource(tail string) []byte {
	header := []byte("#include \"tree_sitter/parser.h\"\n#define LANGUAGE_VERSION 14\n#define STATE_COUNT 321\n")
	src := make([]byte, 0, len(header)+len(tail))
	src = append(src, header...)
	return append(src, tail...)
}
