(() => {
  'use strict';

  // Pure-JS Byte-mode QR Code encoder (Versions 1..14, EC Level L) with SVG renderer.
  // Designed for strict CSP environments (no inline style attributes, no external CDN).
  const GF_EXP = new Uint8Array(512);
  const GF_LOG = new Uint8Array(256);
  (() => {
    let x = 1;
    for (let i = 0; i < 255; i++) {
      GF_EXP[i] = x;
      GF_LOG[x] = i;
      x <<= 1;
      if (x & 0x100) x ^= 0x11d;
    }
    for (let i = 255; i < 512; i++) GF_EXP[i] = GF_EXP[i - 255];
  })();

  const gfMul = (a, b) => (a === 0 || b === 0 ? 0 : GF_EXP[GF_LOG[a] + GF_LOG[b]]);

  const rsGenPoly = (deg) => {
    let poly = [1];
    for (let i = 0; i < deg; i++) {
      const next = new Array(poly.length + 1).fill(0);
      const root = GF_EXP[i];
      for (let j = 0; j < poly.length; j++) {
        next[j] ^= poly[j];
        next[j + 1] ^= gfMul(poly[j], root);
      }
      poly = next;
    }
    return poly;
  };

  const rsCompute = (data, ecCount) => {
    const gen = rsGenPoly(ecCount);
    const res = new Uint8Array(data.length + ecCount);
    res.set(data);
    for (let i = 0; i < data.length; i++) {
      const factor = res[i];
      if (factor === 0) continue;
      for (let j = 0; j < gen.length; j++) {
        res[i + j] ^= gfMul(gen[j], factor);
      }
    }
    return res.slice(data.length);
  };

  // Version 1..14 Level L specs: [totalDataCodewords, ecPerBlock, g1Blocks, g1Data, g2Blocks, g2Data, alignCenters]
  const SPECS = {
    1:  [19,   7,  1, 19, 0,  0, []],
    2:  [34,  10,  1, 34, 0,  0, [6, 18]],
    3:  [55,  15,  1, 55, 0,  0, [6, 22]],
    4:  [80,  20,  1, 80, 0,  0, [6, 26]],
    5:  [108, 26,  1, 108, 0, 0, [6, 30]],
    6:  [136, 18,  2, 68, 0,  0, [6, 34]],
    7:  [156, 20,  2, 78, 0,  0, [6, 22, 38]],
    8:  [194, 24,  2, 97, 0,  0, [6, 24, 42]],
    9:  [232, 30,  2, 116, 0, 0, [6, 26, 46]],
    10: [274, 18,  2, 68, 2, 69, [6, 28, 50]],
    11: [324, 20,  4, 81, 0,  0, [6, 30, 54]],
    12: [370, 24,  2, 92, 2, 93, [6, 32, 58]],
    13: [428, 26,  4, 107, 0, 0, [6, 34, 62]],
    14: [461, 30,  3, 115, 1, 116, [6, 26, 46, 66]],
  };

  const REMAINDER_BITS = { 1: 0, 2: 7, 3: 7, 4: 7, 5: 7, 6: 7, 7: 0, 8: 0, 9: 0, 10: 0, 11: 0, 12: 0, 13: 0, 14: 3 };

  const pickVersion = (byteLen) => {
    for (let v = 1; v <= 14; v++) {
      const capBits = SPECS[v][0] * 8;
      const headerBits = v >= 10 ? 20 : 12;
      if (headerBits + byteLen * 8 <= capBits) return v;
    }
    return 0;
  };

  const buildCodewords = (bytes, version) => {
    const [totalData, ecPerBlock, g1Count, g1Len, g2Count, g2Len] = SPECS[version];
    const bits = [];
    const pushBits = (val, width) => {
      for (let i = width - 1; i >= 0; i--) bits.push((val >>> i) & 1);
    };

    pushBits(0b0100, 4); // Byte mode indicator
    pushBits(bytes.length, version >= 10 ? 16 : 8);
    for (const b of bytes) pushBits(b, 8);

    const maxBits = totalData * 8;
    const term = Math.min(4, maxBits - bits.length);
    for (let i = 0; i < term; i++) bits.push(0);
    while (bits.length % 8 !== 0) bits.push(0);

    const data = new Uint8Array(totalData);
    for (let i = 0; i < bits.length; i += 8) {
      let val = 0;
      for (let b = 0; b < 8; b++) val = (val << 1) | bits[i + b];
      data[i >> 3] = val;
    }
    let idx = bits.length >> 3;
    let padIdx = 0;
    while (idx < totalData) {
      data[idx++] = padIdx % 2 === 0 ? 0xec : 0x11;
      padIdx++;
    }

    const dataBlocks = [];
    const ecBlocks = [];
    let offset = 0;
    for (let i = 0; i < g1Count; i++) {
      const blk = data.slice(offset, offset + g1Len);
      offset += g1Len;
      dataBlocks.push(blk);
      ecBlocks.push(rsCompute(blk, ecPerBlock));
    }
    for (let i = 0; i < g2Count; i++) {
      const blk = data.slice(offset, offset + g2Len);
      offset += g2Len;
      dataBlocks.push(blk);
      ecBlocks.push(rsCompute(blk, ecPerBlock));
    }

    const out = [];
    const maxDataLen = Math.max(g1Len, g2Len);
    for (let c = 0; c < maxDataLen; c++) {
      for (const blk of dataBlocks) if (c < blk.length) out.push(blk[c]);
    }
    for (let c = 0; c < ecPerBlock; c++) {
      for (const blk of ecBlocks) if (c < blk.length) out.push(blk[c]);
    }
    return out;
  };

  const bchFormat = (mask) => {
    const data = (0b01 << 3) | mask; // EC Level L = 01
    let d = data << 10;
    const poly = 0x537;
    for (let i = 14; i >= 10; i--) {
      if ((d >>> i) & 1) d ^= poly << (i - 10);
    }
    return ((data << 10) | d) ^ 0x5412;
  };

  const bchVersion = (version) => {
    if (version < 7) return 0;
    let d = version << 12;
    const poly = 0x1f25;
    for (let i = 17; i >= 12; i--) {
      if ((d >>> i) & 1) d ^= poly << (i - 12);
    }
    return (version << 12) | d;
  };

  const maskBit = (pattern, r, c) => {
    switch (pattern) {
      case 0: return (r + c) % 2 === 0;
      case 1: return r % 2 === 0;
      case 2: return c % 3 === 0;
      case 3: return (r + c) % 3 === 0;
      case 4: return ((Math.floor(r / 2) + Math.floor(c / 3)) % 2) === 0;
      case 5: return ((r * c) % 2) + ((r * c) % 3) === 0;
      case 6: return ((((r * c) % 2) + ((r * c) % 3)) % 2) === 0;
      case 7: return ((((r + c) % 2) + ((r * c) % 3)) % 2) === 0;
      default: return false;
    }
  };

  const penaltyScore = (mat) => {
    const n = mat.length;
    let score = 0;

    // Rule 1 & Rule 4 counts
    let darkCount = 0;
    for (let r = 0; r < n; r++) {
      let runRow = 1;
      let runCol = 1;
      for (let c = 0; c < n; c++) {
        if (mat[r][c]) darkCount++;
        if (c > 0) {
          if (mat[r][c] === mat[r][c - 1]) runRow++;
          else {
            if (runRow >= 5) score += 3 + (runRow - 5);
            runRow = 1;
          }
          if (mat[c][r] === mat[c - 1][r]) runCol++;
          else {
            if (runCol >= 5) score += 3 + (runCol - 5);
            runCol = 1;
          }
        }
      }
      if (runRow >= 5) score += 3 + (runRow - 5);
      if (runCol >= 5) score += 3 + (runCol - 5);
    }

    // Rule 2: 2x2 blocks
    for (let r = 0; r < n - 1; r++) {
      for (let c = 0; c < n - 1; c++) {
        const v = mat[r][c];
        if (v === mat[r][c + 1] && v === mat[r + 1][c] && v === mat[r + 1][c + 1]) {
          score += 3;
        }
      }
    }

    // Rule 3: finder-like 1011101 patterns
    const checkSeq = (arr) => {
      for (let i = 0; i <= arr.length - 7; i++) {
        if (
          arr[i] === 1 && arr[i + 1] === 0 && arr[i + 2] === 1 &&
          arr[i + 3] === 1 && arr[i + 4] === 1 && arr[i + 5] === 0 && arr[i + 6] === 1
        ) {
          const left4Zero = i >= 4 && arr[i - 1] === 0 && arr[i - 2] === 0 && arr[i - 3] === 0 && arr[i - 4] === 0;
          const right4Zero = i + 10 < arr.length && arr[i + 7] === 0 && arr[i + 8] === 0 && arr[i + 9] === 0 && arr[i + 10] === 0;
          if (left4Zero || right4Zero) score += 40;
        }
      }
    };
    const colBuf = new Uint8Array(n);
    for (let r = 0; r < n; r++) {
      checkSeq(mat[r]);
      for (let c = 0; c < n; c++) colBuf[c] = mat[c][r];
      checkSeq(colBuf);
    }

    // Rule 4: balance ratio
    const percent = (darkCount * 100) / (n * n);
    const k = Math.floor(Math.abs(percent - 50) / 5);
    score += k * 10;
    return score;
  };

  const buildMatrix = (text) => {
    const bytes = new TextEncoder().encode(String(text || ''));
    const version = pickVersion(bytes.length);
    if (!version) return null;

    const size = version * 4 + 17;
    const base = Array.from({ length: size }, () => new Uint8Array(size));
    const fixed = Array.from({ length: size }, () => new Uint8Array(size));

    const setFixed = (r, c, v) => {
      if (r < 0 || c < 0 || r >= size || c >= size) return;
      base[r][c] = v ? 1 : 0;
      fixed[r][c] = 1;
    };

    const drawFinder = (r0, c0) => {
      for (let dr = -1; dr <= 7; dr++) {
        for (let dc = -1; dc <= 7; dc++) {
          const r = r0 + dr;
          const c = c0 + dc;
          if (r < 0 || c < 0 || r >= size || c >= size) continue;
          const inOuter = dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6;
          const onBorder = dr === 0 || dr === 6 || dc === 0 || dc === 6;
          const inCore = dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4;
          setFixed(r, c, inOuter && (onBorder || inCore));
        }
      }
    };

    drawFinder(0, 0);
    drawFinder(0, size - 7);
    drawFinder(size - 7, 0);

    // Alignment patterns
    const centers = SPECS[version][6];
    for (const cr of centers) {
      for (const cc of centers) {
        const overlapsFinder =
          (cr <= 8 && cc <= 8) ||
          (cr <= 8 && cc >= size - 9) ||
          (cr >= size - 9 && cc <= 8);
        if (overlapsFinder) continue;
        for (let dr = -2; dr <= 2; dr++) {
          for (let dc = -2; dc <= 2; dc++) {
            const dark = Math.abs(dr) === 2 || Math.abs(dc) === 2 || (dr === 0 && dc === 0);
            setFixed(cr + dr, cc + dc, dark);
          }
        }
      }
    }

    // Timing patterns
    for (let i = 8; i < size - 8; i++) {
      const dark = i % 2 === 0;
      setFixed(6, i, dark);
      setFixed(i, 6, dark);
    }

    // Dark module + reserve format info areas
    setFixed(size - 8, 8, 1);
    for (let i = 0; i < 9; i++) {
      if (i !== 6) {
        if (!fixed[8][i]) setFixed(8, i, 0);
        if (!fixed[i][8]) setFixed(i, 8, 0);
      }
    }
    for (let i = 0; i < 8; i++) {
      setFixed(8, size - 1 - i, 0);
      if (i < 7) setFixed(size - 1 - i, 8, 0);
    }

    // Version info (>= 7)
    if (version >= 7) {
      const verBits = bchVersion(version);
      for (let i = 0; i < 18; i++) {
        const bit = (verBits >>> i) & 1;
        const a = Math.floor(i / 3);
        const b = size - 11 + (i % 3);
        setFixed(a, b, bit);
        setFixed(b, a, bit);
      }
    }

    const codewords = buildCodewords(bytes, version);
    const totalBits = codewords.length * 8 + (REMAINDER_BITS[version] || 0);
    const bitStream = new Uint8Array(totalBits);
    for (let i = 0; i < codewords.length; i++) {
      for (let b = 0; b < 8; b++) {
        bitStream[i * 8 + b] = (codewords[i] >>> (7 - b)) & 1;
      }
    }

    // Zigzag module placement
    let bitIdx = 0;
    let dirUp = true;
    for (let col = size - 1; col >= 0; col -= 2) {
      if (col === 6) col--;
      for (let step = 0; step < size; step++) {
        const row = dirUp ? size - 1 - step : step;
        for (let dx = 0; dx < 2; dx++) {
          const c = col - dx;
          if (!fixed[row][c]) {
            base[row][c] = bitIdx < bitStream.length ? bitStream[bitIdx++] : 0;
          }
        }
      }
      dirUp = !dirUp;
    }

    let bestMat = null;
    let bestScore = Infinity;

    for (let pattern = 0; pattern < 8; pattern++) {
      const mat = Array.from({ length: size }, (_, r) => {
        const row = new Uint8Array(size);
        for (let c = 0; c < size; c++) {
          row[c] = fixed[r][c] ? base[r][c] : (base[r][c] ^ (maskBit(pattern, r, c) ? 1 : 0));
        }
        return row;
      });

      const fmt = bchFormat(pattern);
      for (let i = 0; i < 15; i++) {
        const bit = (fmt >>> i) & 1;
        if (i < 6) mat[i][8] = bit;
        else if (i < 8) mat[i + 1][8] = bit;
        else mat[size - 15 + i][8] = bit;

        if (i < 8) mat[8][size - 1 - i] = bit;
        else if (i < 9) mat[8][15 - i] = bit;
        else mat[8][14 - i] = bit;
      }

      const sc = penaltyScore(mat);
      if (sc < bestScore) {
        bestScore = sc;
        bestMat = mat;
      }
    }
    return bestMat;
  };

  const renderSVG = (container, text) => {
    if (!container) return false;
    container.replaceChildren();
    const mat = buildMatrix(text);
    if (!mat) return false;

    const n = mat.length;
    const ns = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('viewBox', `0 0 ${n} ${n}`);
    svg.setAttribute('role', 'img');
    svg.setAttribute('aria-label', 'Kode QRIS pembayaran');
    svg.setAttribute('shape-rendering', 'crispEdges');

    let d = '';
    for (let r = 0; r < n; r++) {
      for (let c = 0; c < n; c++) {
        if (mat[r][c]) d += `M${c} ${r}h1v1h-1z`;
      }
    }
    const path = document.createElementNS(ns, 'path');
    path.setAttribute('fill', '#1c2024');
    path.setAttribute('d', d);
    svg.appendChild(path);
    container.appendChild(svg);
    return true;
  };

  if (typeof window !== 'undefined') {
    window.LaunchpadQR = Object.freeze({ buildMatrix, renderSVG });
  }
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = { buildMatrix, renderSVG };
  }
})();
