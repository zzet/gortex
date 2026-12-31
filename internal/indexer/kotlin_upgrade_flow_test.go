//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Real-source fixture: the kotlinx.coroutines flow library trimmed to the
// declarations the scrabble benchmark uses (signatures and bodies verbatim,
// KDoc dropped) plus the benchmark files verbatim. The benchmark's chained
// flatMapConcat calls bind through receiver-type inference: the first call
// lands on the Flow extension, the next on the Flow it returns.
const kotlinFlowCollectorSrc = `package kotlinx.coroutines.flow

public interface FlowCollector<in T> {
    public suspend fun emit(value: T)
}
`

const kotlinFlowSrc = `package kotlinx.coroutines.flow

public interface Flow<out T> {
    public suspend fun collect(collector: FlowCollector<T>)
}

public abstract class AbstractFlow<T> : Flow<T>, CancellableFlow<T> {
    public final override suspend fun collect(collector: FlowCollector<T>) {
        val safeCollector = SafeCollector(collector, coroutineContext)
        try {
            collectSafely(safeCollector)
        } finally {
            safeCollector.releaseIntercepted()
        }
    }

    public abstract suspend fun collectSafely(collector: FlowCollector<T>)
}
`

const kotlinFlowBuildersSrc = `package kotlinx.coroutines.flow

public fun <T> flow(@BuilderInference block: suspend FlowCollector<T>.() -> Unit): Flow<T> = SafeFlow(block)

private class SafeFlow<T>(private val block: suspend FlowCollector<T>.() -> Unit) : AbstractFlow<T>() {
    override suspend fun collectSafely(collector: FlowCollector<T>) {
        collector.block()
    }
}

public fun <T> Iterable<T>.asFlow(): Flow<T> = flow {
    forEach { value ->
        emit(value)
    }
}

public fun <T> Iterator<T>.asFlow(): Flow<T> = flow {
    forEach { value ->
        emit(value)
    }
}

public fun <T> flowOf(vararg elements: T): Flow<T> = flow {
    for (element in elements) {
        emit(element)
    }
}

public fun <T> flowOf(value: T): Flow<T> = flow {
    emit(value)
}
`

// flatMapConcat and flattenConcat as kotlinx.coroutines 1.2.1 wrote them.
const kotlinFlowMergeOldSrc = `package kotlinx.coroutines.flow

public fun <T, R> Flow<T>.flatMapConcat(transform: suspend (value: T) -> Flow<R>): Flow<R> = flow {
    collect { value ->
        transform(value).collect { innerValue ->
            emit(innerValue)
        }
    }
}

public fun <T> Flow<Flow<T>>.flattenConcat(): Flow<T> = flow {
    collect { value ->
        value.collect { innerValue ->
            emit(innerValue)
        }
    }
}
`

// flatMapConcat and flattenConcat as kotlinx.coroutines 1.10.2 wrote them.
const kotlinFlowMergeNewSrc = `package kotlinx.coroutines.flow

public fun <T, R> Flow<T>.flatMapConcat(transform: suspend (value: T) -> Flow<R>): Flow<R> =
    map(transform).flattenConcat()

public fun <T> Flow<Flow<T>>.flattenConcat(): Flow<T> = flow {
    collect { value -> emitAll(value) }
}
`

const kotlinFlowTransformSrc = `package kotlinx.coroutines.flow

public inline fun <T, R> Flow<T>.transform(
    @BuilderInference crossinline transform: suspend FlowCollector<R>.(value: T) -> Unit
): Flow<R> = flow {
    collect { value ->
        return@collect transform(value)
    }
}

public inline fun <T, R> Flow<T>.map(crossinline transform: suspend (value: T) -> R): Flow<R> = transform { value ->
    return@transform emit(transform(value))
}
`

const kotlinFlowCollectSrc = `package kotlinx.coroutines.flow

public suspend fun <T> FlowCollector<T>.emitAll(flow: Flow<T>) {
    ensureActive()
    flow.collect(this)
}
`

const kotlinFlowReduceSrc = `package kotlinx.coroutines.flow

public suspend fun <S, T : S> Flow<T>.reduce(operation: suspend (accumulator: S, value: T) -> S): S {
    var accumulator: Any? = NULL

    collect { value ->
        accumulator = if (accumulator !== NULL) {
            @Suppress("UNCHECKED_CAST")
            operation(accumulator as S, value)
        } else {
            value
        }
    }

    if (accumulator === NULL) throw NoSuchElementException("Empty flow can't be reduced")
    @Suppress("UNCHECKED_CAST")
    return accumulator as S
}

public suspend inline fun <T, R> Flow<T>.fold(
    initial: R,
    crossinline operation: suspend (acc: R, value: T) -> R
): R {
    var accumulator = initial
    collect { value ->
        accumulator = operation(accumulator, value)
    }
    return accumulator
}
`

const kotlinScrabbleBaseSrc = `package benchmarks.flow.scrabble

import org.openjdk.jmh.annotations.*
import java.io.*
import java.util.stream.*
import java.util.zip.*

@State(Scope.Benchmark)
abstract class ShakespearePlaysScrabble {
    @Throws(Exception::class)
    abstract fun play(): List<Map.Entry<Int, List<String>>>

    public class MutableLong {
        var value: Long = 0
        fun get(): Long {
            return value
        }

        fun incAndSet(): MutableLong {
            value++
            return this
        }

        fun add(other: MutableLong): MutableLong {
            value += other.value
            return this
        }
    }

    public interface LongWrapper {
        fun get(): Long

        fun incAndSet(): LongWrapper {
            return object : LongWrapper {
                override fun get(): Long = this@LongWrapper.get() + 1L
            }
        }

        fun add(other: LongWrapper): LongWrapper {
            return object : LongWrapper {
                override fun get(): Long = this@LongWrapper.get() + other.get()
            }
        }

        companion object {
            fun zero(): LongWrapper {
                return object : LongWrapper {
                    override fun get(): Long = 0L
                }
            }
        }
    }

    @JvmField
    public val letterScores: IntArray = intArrayOf(1, 3, 3, 2, 1, 4, 2, 4, 1, 8, 5, 1, 3, 1, 1, 3, 10, 1, 1, 1, 1, 4, 4, 8, 4, 10)

    @JvmField
    public val scrabbleAvailableLetters: IntArray =
        intArrayOf(9, 2, 2, 1, 12, 2, 3, 2, 9, 1, 1, 4, 2, 6, 8, 2, 1, 6, 4, 6, 4, 2, 2, 1, 2, 1)

    @JvmField
    public val scrabbleWords: Set<String> = readResource("ospd.txt.gz")

    @JvmField
    public val shakespeareWords: Set<String> = readResource("words.shakespeare.txt.gz")

    private fun readResource(path: String) =
        BufferedReader(InputStreamReader(GZIPInputStream(this.javaClass.classLoader.getResourceAsStream(path)))).lines()
            .map { it.lowercase() }.collect(Collectors.toSet())

    init {
        val expected = listOf(120 to listOf("jezebel", "quickly"),
            118 to listOf("zephyrs"), 116 to listOf("equinox"))
        val actual = play().map { it.key to it.value }
        if (expected != actual) {
            error("Incorrect benchmark, output: $actual")
        }
    }
}
`

const kotlinIterableSpliteratorSrc = `package benchmarks.flow.scrabble

import java.util.*

object IterableSpliterator {
    @JvmStatic
    public fun <T> of(spliterator: Spliterator<T>): Iterable<T> = Iterable { Spliterators.iterator(spliterator) }
}
`

const kotlinFlowPlaysScrabbleSrc = `package benchmarks.flow.scrabble

import kotlinx.coroutines.*
import kotlinx.coroutines.flow.*
import org.openjdk.jmh.annotations.*
import java.lang.Long.max
import java.util.*
import java.util.concurrent.TimeUnit
import kotlin.math.*

@Warmup(iterations = 7, time = 1, timeUnit = TimeUnit.SECONDS)
@Measurement(iterations = 7, time = 1, timeUnit = TimeUnit.SECONDS)
@Fork(value = 1)
@BenchmarkMode(Mode.AverageTime)
@OutputTimeUnit(TimeUnit.MILLISECONDS)
@State(Scope.Benchmark)
open class FlowPlaysScrabbleBase : ShakespearePlaysScrabble() {

    @Benchmark
    public override fun play(): List<Map.Entry<Int, List<String>>> {
        val scoreOfALetter = { letter: Int -> flowOf(letterScores[letter - 'a'.toInt()]) }

        val letterScore = { entry: Map.Entry<Int, LongWrapper> ->
            flowOf(
                letterScores[entry.key - 'a'.toInt()] * Integer.min(
                    entry.value.get().toInt(),
                    scrabbleAvailableLetters[entry.key - 'a'.toInt()]
                )
            )
        }

        val toIntegerStream = { string: String ->
            IterableSpliterator.of(string.chars().boxed().spliterator()).asFlow()
        }

        val histoOfLetters = { word: String ->
            flow {
                emit(toIntegerStream(word).fold(HashMap<Int, LongWrapper>()) { accumulator, value ->
                    var newValue: LongWrapper? = accumulator[value]
                    if (newValue == null) {
                        newValue = LongWrapper.zero()
                    }
                    accumulator[value] = newValue.incAndSet()
                    accumulator
                })
            }
        }

        val blank = { entry: Map.Entry<Int, LongWrapper> ->
            flowOf(max(0L, entry.value.get() - scrabbleAvailableLetters[entry.key - 'a'.toInt()]))
        }

        val nBlanks = { word: String ->
            flow {
                emit(histoOfLetters(word)
                    .flatMapConcat { map -> map.entries.iterator().asFlow() }
                    .flatMapConcat({ blank(it) })
                    .reduce { a, b -> a + b })
            }
        }

        val checkBlanks = { word: String ->
            nBlanks(word).flatMapConcat { l -> flowOf(l <= 2L) }
        }

        val score2 = { word: String ->
            flow {
                emit(histoOfLetters(word)
                    .flatMapConcat { map -> map.entries.iterator().asFlow() }
                    .flatMapConcat { letterScore(it) }
                    .reduce { a, b -> a + b })
            }
        }

        val first3 = { word: String ->
            IterableSpliterator.of(word.chars().boxed().limit(3).spliterator()).asFlow()
        }

        val last3 = { word: String ->
            IterableSpliterator.of(word.chars().boxed().skip(3).spliterator()).asFlow()
        }

        val toBeMaxed = { word: String -> flowOf(first3(word), last3(word)).flattenConcat() }

        // Bonus for double letter
        val bonusForDoubleLetter = { word: String ->
            flow {
                emit(toBeMaxed(word)
                    .flatMapConcat { scoreOfALetter(it) }
                    .reduce { a, b -> max(a, b) })
            }
        }

        val score3 = { word: String ->
            flow {
                emit(flowOf(
                    score2(word), score2(word),
                    bonusForDoubleLetter(word),
                    bonusForDoubleLetter(word),
                    flowOf(if (word.length == 7) 50 else 0)
                ).flattenConcat().reduce { a, b -> a + b })
            }
        }

        val buildHistoOnScore: (((String) -> Flow<Int>) -> Flow<TreeMap<Int, List<String>>>) = { score ->
            flow {
                emit(shakespeareWords.asFlow()
                    .filter({ scrabbleWords.contains(it) && checkBlanks(it).single() })
                    .fold(TreeMap<Int, List<String>>(Collections.reverseOrder())) { acc, value ->
                        val key = score(value).single()
                        var list = acc[key] as MutableList<String>?
                        if (list == null) {
                            list = ArrayList()
                            acc[key] = list
                        }
                        list.add(value)
                        acc
                    })
            }
        }

        return runBlocking {
            buildHistoOnScore(score3)
                .flatMapConcat { map -> map.entries.iterator().asFlow() }
                .take(3)
                .toList()
        }
    }
}
`

const kotlinScrabbleBenchmarkPath = "benchmarks/src/jmh/kotlin/benchmarks/flow/scrabble/FlowPlaysScrabbleBase.kt"
const kotlinFlowMergePath = "kotlinx-coroutines-core/common/src/flow/operators/Merge.kt"

func kotlinFlowFixtureFiles(mergeSrc string) map[string]string {
	files := map[string]string{
		"kotlinx-coroutines-core/common/src/flow/FlowCollector.kt": kotlinFlowCollectorSrc,
		"kotlinx-coroutines-core/common/src/flow/Flow.kt":          kotlinFlowSrc,
		"kotlinx-coroutines-core/common/src/flow/Builders.kt":      kotlinFlowBuildersSrc,
		kotlinFlowMergePath: mergeSrc,
		"kotlinx-coroutines-core/common/src/flow/operators/Transform.kt":                 kotlinFlowTransformSrc,
		"kotlinx-coroutines-core/common/src/flow/terminal/Collect.kt":                    kotlinFlowCollectSrc,
		"kotlinx-coroutines-core/common/src/flow/terminal/Reduce.kt":                     kotlinFlowReduceSrc,
		"benchmarks/src/jmh/kotlin/benchmarks/flow/scrabble/ShakespearePlaysScrabble.kt": kotlinScrabbleBaseSrc,
		"benchmarks/src/jmh/kotlin/benchmarks/flow/scrabble/IterableSpliterator.kt":      kotlinIterableSpliteratorSrc,
		kotlinScrabbleBenchmarkPath: kotlinFlowPlaysScrabbleSrc,
	}
	return files
}

func writeKotlinFlowFixture(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, text := range files {
		writeFileMk(t, filepath.Join(dir, filepath.FromSlash(rel)), text)
	}
}

// The chained flatMapConcat calls of the real benchmark must land on the
// Flow extension the library declares. The extractor records a chain's call
// at the line the receiver expression starts (55, 63, 68, 88 — the review's
// :55 and :68), and the extension node carries its receiver: Flow.flatMapConcat.
func requireKotlinFlowChainsBound(t *testing.T, store graph.Store, when string) {
	t.Helper()
	caller := kotlinScrabbleBenchmarkPath + "::FlowPlaysScrabbleBase.play"
	want := kotlinFlowMergePath + "::Flow.flatMapConcat"
	byLine := map[int][]string{}
	for _, e := range store.GetOutEdges(caller) {
		if e.Kind == graph.EdgeCalls {
			byLine[e.Line] = append(byLine[e.Line], e.To)
		}
	}
	for _, line := range []int{55, 63, 68, 88} {
		require.Contains(t, byLine[line], want, "%s: flatMapConcat chain line %d (targets %v)", when, line, byLine[line])
	}
}

func TestKotlinUpgradeKeepsFlowExtensionChains(t *testing.T) {
	dir := t.TempDir()
	writeKotlinFlowFixture(t, dir, kotlinFlowFixtureFiles(kotlinFlowMergeOldSrc))
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	requireKotlinFlowChainsBound(t, store, "fresh index")

	// Simulate the store an older extractor left: no kotlin_imports stamp
	// on the file nodes, and the recorded kotlin extractor version older.
	var restamped []*graph.Node
	for _, n := range store.AllNodes() {
		if n.Kind != graph.KindFile || n.Meta["kotlin_imports"] == nil {
			continue
		}
		cp := *n
		cp.Meta = map[string]any{}
		for k, v := range n.Meta {
			cp.Meta[k] = v
		}
		delete(cp.Meta, "kotlin_imports")
		restamped = append(restamped, &cp)
	}
	require.NotEmpty(t, restamped, "fixture must carry kotlin_imports stamps")
	store.AddBatch(restamped, nil)
	for _, n := range store.GetFileNodes(kotlinScrabbleBenchmarkPath) {
		require.Nil(t, n.Meta["kotlin_imports"], "stamp strip must persist")
	}

	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"kotlin": 7})
	require.NoError(t, store.SetRepoIndexState(state))

	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, len(kotlinFlowFixtureFiles(kotlinFlowMergeOldSrc)), res.StaleFileCount, "upgrade must re-read every Kotlin file")
	requireKotlinFlowChainsBound(t, store, "extractor upgrade")

	freshIdx, fresh := newSQLiteIndexer(t)
	freshIdx.SetRootPath(dir)
	_, err = freshIdx.Index(dir)
	require.NoError(t, err)
	require.Equal(t, callRows(fresh), callRows(store), "upgrade rows must match a fresh index")
}

func TestKotlinLibraryUpgradeKeepsFlowExtensionChains(t *testing.T) {
	dir := t.TempDir()
	writeKotlinFlowFixture(t, dir, kotlinFlowFixtureFiles(kotlinFlowMergeOldSrc))
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	requireKotlinFlowChainsBound(t, store, "fresh index")

	// The library upgrades: flatMapConcat keeps its signature but its body
	// becomes map(transform).flattenConcat(), as in kotlinx.coroutines 1.10.2.
	writeFile(t, filepath.Join(dir, filepath.FromSlash(kotlinFlowMergePath)), kotlinFlowMergeNewSrc)
	_, err = idx.IncrementalReindexPaths(dir, []string{filepath.Join(dir, filepath.FromSlash(kotlinFlowMergePath))})
	require.NoError(t, err)
	requireKotlinFlowChainsBound(t, store, "library upgrade")

	// An ordinary save of the benchmark keeps the chains too.
	writeFile(t, filepath.Join(dir, filepath.FromSlash(kotlinScrabbleBenchmarkPath)), kotlinFlowPlaysScrabbleSrc)
	_, err = idx.IncrementalReindexPaths(dir, []string{filepath.Join(dir, filepath.FromSlash(kotlinScrabbleBenchmarkPath))})
	require.NoError(t, err)
	requireKotlinFlowChainsBound(t, store, "ordinary save")

	freshIdx, fresh := newSQLiteIndexer(t)
	freshIdx.SetRootPath(dir)
	_, err = freshIdx.Index(dir)
	require.NoError(t, err)
	require.Equal(t, callRows(fresh), callRows(store), "library upgrade rows must match a fresh index")
}

// TestKotlinImportRestampDecision guards the root cause of the upgrade loss:
// a visibility-stamp move confined to the Kotlin (or Java) import sections of
// a file whose source bytes are unchanged is the extractor first recording
// imports, not an import edit, so it keeps the proven links. A genuine import
// edit (changed source) or a C# using move still re-prices verdicts.
func TestKotlinImportRestampDecision(t *testing.T) {
	dir := t.TempDir()
	writeKotlinFlowFixture(t, dir, kotlinFlowFixtureFiles(kotlinFlowMergeOldSrc))
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	freshNodes := store.GetFileNodes(kotlinScrabbleBenchmarkPath)
	require.NotEmpty(t, freshNodes)
	src := []byte(kotlinFlowPlaysScrabbleSrc)

	// priorNodes: the same file as an older extractor left it, without the
	// kotlin_imports stamp the fresh extraction records.
	priorNodes := make([]*graph.Node, 0, len(freshNodes))
	for _, n := range freshNodes {
		cp := *n
		cp.Meta = map[string]any{}
		for k, v := range n.Meta {
			cp.Meta[k] = v
		}
		delete(cp.Meta, "kotlin_imports")
		priorNodes = append(priorNodes, &cp)
	}

	stage := &incrementalBatchStage{
		relPath:    kotlinScrabbleBenchmarkPath,
		src:        src,
		priorNodes: priorNodes,
		result:     &parser.ExtractionResult{Nodes: freshNodes},
	}
	require.True(t, stage.importOnlyRestamp(idx), "import-only restamp on unchanged source keeps the proven links")

	// A genuine edit changes the source bytes: the imports may have moved, so
	// the snapshot must drop as before.
	edited := &incrementalBatchStage{
		relPath:    kotlinScrabbleBenchmarkPath,
		src:        append(append([]byte{}, src...), []byte("\n// edited\n")...),
		priorNodes: priorNodes,
		result:     &parser.ExtractionResult{Nodes: freshNodes},
	}
	require.False(t, edited.importOnlyRestamp(idx), "an import edit on changed source re-prices verdicts")

	// A C# using move is not import-only: extension visibility changed.
	csFresh := make([]*graph.Node, 0, len(freshNodes))
	for _, n := range freshNodes {
		cp := *n
		cp.Meta = map[string]any{}
		for k, v := range n.Meta {
			cp.Meta[k] = v
		}
		if n.Kind == graph.KindFile {
			cp.Meta["usings"] = []string{"Some.New.Namespace"}
		}
		csFresh = append(csFresh, &cp)
	}
	csStage := &incrementalBatchStage{
		relPath:    kotlinScrabbleBenchmarkPath,
		src:        src,
		priorNodes: priorNodes,
		result:     &parser.ExtractionResult{Nodes: csFresh},
	}
	require.False(t, csStage.importOnlyRestamp(idx), "a C# using move re-prices extension visibility")
}
