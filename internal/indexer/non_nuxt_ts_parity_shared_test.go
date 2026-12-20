package indexer

const (
	parityTSConfigBase = `{"compilerOptions":{"baseUrl":"."}}`
	parityTSConfig     = `{"extends":"./tsconfig.base.json","compilerOptions":{"paths":{"@/*":["src/*"]}}}`
	parityConsumer     = "import { Example, missing } from '@/provider'\n" +
		"export function Use(): number { missing(); return Example(); }\n"
	parityProviderBase = "export function Example(): number { return localA(); }\n" +
		"export function Caller(): number { return Example(); }\n" +
		"export function Other(x: number): number { return x; }\n" +
		"function localA(): number { return 1; }\n" +
		"function localB(): number { return 2; }\n"
)
