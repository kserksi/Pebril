const zip32Limit = 0xfffffffe;
export const browserZipLimit = 256 * 1024 * 1024;

const nameEncoder = new TextEncoder();
const flags = 0x0808;
const dosDate = 0x0021;

const crcTable = Uint32Array.from({length: 256}, (_, index) => {
  let crc = index;
  for (let bit = 0; bit < 8; bit++) {
    crc = (crc >>> 1) ^ ((crc & 1) ? 0xedb88320 : 0);
  }
  return crc;
});

function record(signature, length, fields16 = [], fields32 = []) {
  const bytes = new Uint8Array(length);
  const view = new DataView(bytes.buffer);
  view.setUint32(0, signature, true);
  for (const [offset, value] of fields16) view.setUint16(offset, value, true);
  for (const [offset, value] of fields32) view.setUint32(offset, value, true);
  return bytes;
}

function prepare(files, byteLimit, capacity) {
  if (!Array.isArray(files) || !files.length) {
    throw new Error('There are no images to export.');
  }
  const names = new Set();
  let total = 22; // End of central directory.
  const entries = [];
  const count = files.length;
  const tooMany = count >= 0xffff;
  for (const file of files) {
    if (!file || typeof file.id !== 'string' || typeof file.name !== 'string' || file.name.length > 0xffff ||
        !/^[a-z0-9_-]+\.[a-z0-9]+$/i.test(file.name) || names.has(file.name.toLowerCase()) ||
        !Number.isSafeInteger(file.bytes) || file.bytes < 0) {
      throw new Error('The server returned an invalid export file list.');
    }
    // Valid names are ASCII. Count both copies without allocating ZIP records
    // for manifests that cannot fit in the first place.
    total += file.bytes + 30 + 16 + 46 + 2 * file.name.length;
    if (tooMany || total > zip32Limit) continue;
    names.add(file.name.toLowerCase());
    entries.push({id: file.id, name: nameEncoder.encode(file.name), bytes: file.bytes});
  }
  if (!Number.isSafeInteger(total)) throw new Error('The ZIP size exceeds the supported range.');
  const fitsZip = !tooMany && total <= zip32Limit;
  capacity?.({count, bytes: total, disk: fitsZip, browser: fitsZip && total <= browserZipLimit});
  if (tooMany) throw new Error('This export exceeds the ZIP limit of 65,534 images.');
  if (total > zip32Limit) throw new Error('This export exceeds the 4 GiB ZIP limit.');
  if (total > byteLimit) throw new Error('This export exceeds the 256 MiB browser download limit.');
  return entries;
}

async function writePayload(body, size, write, signal) {
  if (!body) throw new Error('The image response has no contents.');
  const reader = body.getReader();
  let crc = 0xffffffff;
  let bytes = 0;
  let finished = false;
  try {
    for (;;) {
      signal?.throwIfAborted();
      const {done, value} = await reader.read();
      if (done) {
        finished = true;
        break;
      }
      bytes += value.length;
      if (bytes > size) throw new Error('The downloaded image size differs from the export file list.');
      for (const byte of value) crc = (crc >>> 8) ^ crcTable[(crc ^ byte) & 0xff];
      await write(value);
    }
  } finally {
    if (!finished) await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
  if (bytes !== size) throw new Error('An image download ended early.');
  return (crc ^ 0xffffffff) >>> 0;
}

// STORE preserves the downloaded bytes. The data descriptor follows each file so
// the archive can be written a chunk at a time before its CRC is known.
export async function writeZip(files, {open, write, signal, progress, capacity, byteLimit = zip32Limit}) {
  const entries = prepare(files, byteLimit, capacity);
  const directory = [];
  let position = 0;
  async function emit(bytes) {
    signal?.throwIfAborted();
    await write(bytes);
    position += bytes.length;
  }
  for (const [index, entry] of entries.entries()) {
    signal?.throwIfAborted();
    progress?.(index, entries.length);
    const start = position;
    const nameLength = entry.name.length;
    await emit(record(0x04034b50, 30, [[4, 20], [6, flags], [12, dosDate], [26, nameLength]]));
    await emit(entry.name);
    const body = await open(entry.id);
    const crc = await writePayload(body, entry.bytes, emit, signal);
    await emit(record(0x08074b50, 16, [], [[4, crc], [8, entry.bytes], [12, entry.bytes]]));
    directory.push({entry, start, crc});
  }

  progress?.(entries.length, entries.length);
  const directoryStart = position;
  for (const {entry, start, crc} of directory) {
    await emit(record(0x02014b50, 46,
      [[4, 20], [6, 20], [8, flags], [14, dosDate], [28, entry.name.length]],
      [[16, crc], [20, entry.bytes], [24, entry.bytes], [42, start]]));
    await emit(entry.name);
  }
  await emit(record(0x06054b50, 22, [[8, entries.length], [10, entries.length]],
    [[12, position - directoryStart], [16, directoryStart]]));
}
