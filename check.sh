#!/bin/bash
# Does Linux's count of the bytes a process has written (/proc/<pid>/io, write_bytes) agree with what the disk wrote, when single 4 KiB pages of a cached file change?
# Nothing is judged; the numbers say how other measurements that use this count have to be read.
set -euo pipefail
work=${RUNNER_TEMP:-$(mktemp -d)}/count; mkdir -p "$work"
echo "RESULT machine | $(uname -r) | $(df -T "$work" | tail -1 | awk '{print $1, $2}') | pages in one piece: $(cat /sys/kernel/mm/transparent_hugepage/enabled 2>/dev/null || true)"
cat > "$work/count.py" <<'PY'
# Does the count of written bytes that Linux keeps for a process agree with what reaches the disk, when single pages of 4 KiB in a cached file are changed?
import os, random, re, sys, time

P, MB = 4096, 1 << 20


def process():
    return int(re.search(r'^write_bytes: (\d+)', open('/proc/self/io').read(), re.M)[1])


def disk(path):
    dev = os.stat(path).st_dev
    for line in open('/proc/diskstats'):
        f = line.split()
        if (int(f[0]), int(f[1])) == (os.major(dev), os.minor(dev)):
            return int(f[9]) * 512
    sys.exit('RESULT BAD the disk of the folder is not in /proc/diskstats')


def measured(name, path, asked, work):
    os.sync()
    time.sleep(1)
    a, b = process(), disk(path)
    work()
    os.sync()
    time.sleep(1)
    counted, reached = process() - a, disk(path) - b
    print(f'RESULT {name} | asked for {asked / MB:.0f} MiB | counted for the process {counted / MB:.0f} MiB ({counted / asked:.2f} x) | written by the disk {reached / MB:.0f} MiB ({reached / asked:.2f} x)', flush=True)
    return counted / asked, reached / asked


def main(folder, size):
    pages, rnd = size // P, random.Random(7)
    ratios = {}
    for how, step in ('in pieces of 1 MiB', MB), ('page by page', P):
        path = os.path.join(folder, 'file')
        f = os.open(path, os.O_RDWR | os.O_CREAT | os.O_TRUNC, 0o600)

        def fill():
            for at in range(0, size, step):
                os.pwrite(f, os.urandom(step), at)
            os.fsync(f)
        measured(f'new file, {how}', folder, size, fill)
        for share in .01, .05, .2:
            some = sorted(rnd.sample(range(pages), int(pages * share)))

            def change():
                for n in some:
                    os.pwrite(f, os.urandom(P), n * P)
                os.fsync(f)
            ratios[how, share] = measured(f'file made {how}: {share:.0%} of its pages changed, in order, then fsync', folder, len(some) * P, change)
        # The same after the file has left the memory and was read again.
        os.sync()
        if os.system('sudo sh -c "echo 3 > /proc/sys/vm/drop_caches"') == 0:
            for at in range(0, size, MB):
                os.pread(f, MB, at)
            some = sorted(rnd.sample(range(pages), int(pages * .05)))

            def change():
                for n in some:
                    os.pwrite(f, os.urandom(P), n * P)
                os.fsync(f)
            ratios[how, 'read again'] = measured(f'file made {how}, read again from the disk: 5% of its pages changed', folder, len(some) * P, change)
        os.close(f)
        os.remove(path)
    print('RESULT largest: counted for the process', f'{max(x[0] for x in ratios.values()):.2f} x, written by the disk {max(x[1] for x in ratios.values()):.2f} x of what was asked for')


main(sys.argv[1], int(sys.argv[2]) << 20)
PY
mkdir -p "$work/data"
python3 "$work/count.py" "$work/data" 2048
echo "RESULT done"
