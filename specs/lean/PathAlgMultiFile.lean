/-!
# PathAlgMultiFile: Multi-File/Track Disjointness, DASH Dedup & Finalizer Preservation

Pure-stdlib Lean 4 formal specification (L0) for `core/domain/task/{torrent_files.go,metalink.go}`,
`core/internal/scheduler/finalizer.go`, and `internal/host/engine/{bt/layout.go,extproto/recursive.go,hls/tracks.go,dash/tracks.go}`.
Anchored Go regression tests: `torrent_files_test.go`, `metalink_test.go`, `pathalg_isolation_test.go`,
`dash_test.go`, `multitrack_test.go`, `session_lifecycle_test.go`, `storage_test.go`, and `foundation_test.go`.
-/

namespace PathAlgMultiFile

abbrev Name := List Char
abbrev RelPath := List Name
abbrev DiskState := List (RelPath × String)

/-! ## 1. Minimal Path Sanitization, Pre-Shrunk Dedup & Disk State Models -/

def utf8ByteLen (c : Char) : Nat :=
  if c.toNat < 0x80 then 1 else if c.toNat < 0x800 then 2 else if c.toNat < 0x10000 then 3 else 4
def byteLen : Name → Nat | [] => 0 | c :: cs => utf8ByteLen c + byteLen cs
private theorem byteLen_append (a b : Name) : byteLen (a ++ b) = byteLen a + byteLen b := by
  induction a with | nil => simp [byteLen] | cons _ _ ih => simp [byteLen, ih, Nat.add_assoc]

def isControlChar (c : Char) : Bool := c.toNat < 0x20 || c.toNat == 0x7F
def isWinForbidden (c : Char) : Bool :=
  c == '\\' || c == '<' || c == '>' || c == ':' || c == '"' || c == '|' || c == '?' || c == '*'
def toASCIIUpper (c : Char) : Char := if 97 ≤ c.toNat && c.toNat ≤ 122 then Char.ofNat (c.toNat - 32) else c
def trimRight (p : Char → Bool) (s : Name) : Name := (s.reverse.dropWhile p).reverse
def trimBoth (p : Char → Bool) (s : Name) : Name := trimRight p (s.dropWhile p)
def trimWinTail (s : Name) : Name := trimRight (fun c => c == '.' || c == ' ') s
def isEmptyOrTraversal (s : Name) : Bool := s == [] || s == ['.'] || s == ['.', '.']

def isWinReservedName (s : Name) : Bool :=
  let folded := (trimRight (· == ' ') (s.takeWhile (· != '.'))).map toASCIIUpper
  if folded == "CON".toList || folded == "PRN".toList || folded == "AUX".toList ||
     folded == "NUL".toList || folded == "CONIN$".toList || folded == "CONOUT$".toList then true
  else match folded with
    | [c1, c2, c3, d] => ([c1, c2, c3] == "COM".toList || [c1, c2, c3] == "LPT".toList) &&
        ((49 ≤ d.toNat && d.toNat ≤ 57) || d.toNat == 0x00B9 || d.toNat == 0x00B2 || d.toNat == 0x00B3)
    | _ => false

def truncateUTF8 : Name → Nat → Name
  | [], _ => [] | c :: cs, b => if utf8ByteLen c ≤ b then c :: truncateUTF8 cs (b - utf8ByteLen c) else []
def lastDotIdx (s : Name) : Option Nat :=
  let rec go (idx : Nat) (best : Option Nat) : Name → Option Nat
    | [] => best | c :: cs => go (idx + 1) (if c == '.' then some idx else best) cs
  go 0 none s

def truncateFileName (s : Name) (maxB : Nat) : Name :=
  if maxB == 0 then [] else if byteLen s ≤ maxB then s
  else match lastDotIdx s with
    | some dot =>
      if 0 < dot && dot < s.length - 1 then
        let ext := s.drop dot; if byteLen ext < maxB then
          let pfx := truncateUTF8 (s.take dot) (maxB - byteLen ext)
          if pfx != [] then pfx ++ ext else truncateUTF8 s maxB
        else truncateUTF8 s maxB
      else truncateUTF8 s maxB
    | none => truncateUTF8 s maxB
def sanitizePOSIX (raw : Name) (limit : Nat) : Name :=
  let cleaned := (trimBoth (· == '/') (raw.filter fun c => !isControlChar c)).map fun c => if c == '/' then '_' else c
  if isEmptyOrTraversal cleaned then "download".toList.take limit
  else let t := truncateFileName cleaned limit; if isEmptyOrTraversal t then "download".toList.take limit else t
def sanitizeWindows (raw : Name) (limit : Nat) : Name :=
  let cleaned := trimWinTail ((trimBoth (fun c => c == '/' || c == '\\') (raw.filter fun c => !isControlChar c)).map fun c => if c == '/' || isWinForbidden c then '_' else c)
  if isEmptyOrTraversal cleaned then "download".toList.take limit
  else
    let t := trimWinTail (truncateFileName (if isWinReservedName cleaned then '_' :: cleaned else cleaned) limit)
    if isEmptyOrTraversal t then "download".toList.take limit
    else if isWinReservedName t then
      let rg := trimWinTail ('_' :: truncateFileName t (limit - 1))
      if isEmptyOrTraversal rg then "download".toList.take limit else rg
    else t
def guardSelf (p tag tail base : Name) : Name := if p ++ tag ++ tail == base then p.dropLast ++ tag ++ tail else p ++ tag ++ tail
def preShrunkDedup (stem ext tag : Name) (maxLeaf : Nat) : Name :=
  let base := stem ++ ext
  if byteLen stem + byteLen tag + byteLen ext ≤ maxLeaf then stem ++ tag ++ ext
  else
    let fb := guardSelf (truncateUTF8 base (maxLeaf - byteLen tag)) tag [] base
    if ext != [] && byteLen tag + byteLen ext < maxLeaf then
      let ts := truncateUTF8 stem (maxLeaf - byteLen tag - byteLen ext)
      if ts != [] then guardSelf ts tag ext base else fb
    else fb

def withSuffixRel (p : RelPath) (suf : Name) : RelPath :=
  match p.reverse with | [] => [] | leaf :: revParents => revParents.reverse ++ [leaf ++ suf]
def dirPrefixes (p : RelPath) : List RelPath :=
  let rec go (acc : RelPath) : RelPath → List RelPath
    | [] => [] | [_] => [] | seg :: rest => let cur := acc ++ [seg]; cur :: go cur rest
  go [] p
def sanitizeTorrentDest (segs : RelPath) (partSuffix : Name) (limit : Nat) (isWin : Bool) : RelPath :=
  let maxLeaf := limit - byteLen partSuffix
  let rec go : RelPath → RelPath
    | [] => [] | [last] => [if isWin then sanitizeWindows last maxLeaf else sanitizePOSIX last maxLeaf]
    | h :: t => (if isWin then sanitizeWindows h limit else sanitizePOSIX h limit) :: go t
  go segs

def diskLookup : DiskState → RelPath → Option String
  | [], _ => none | (k, v) :: rest, p => if k == p then some v else diskLookup rest p
def diskRemove (d : DiskState) (p : RelPath) : DiskState := d.filter fun kv => kv.1 != p
def diskPut (d : DiskState) (p : RelPath) (v : String) : DiskState := (p, v) :: diskRemove d p
def diskRename (d : DiskState) (src dst : RelPath) : DiskState :=
  match diskLookup d src with | none => d | some payload => diskPut (diskRemove d src) dst payload
def destOrPartCollidesOld (dest part : RelPath) (seenFiles seenParts usedDirs : List RelPath) : Bool :=
  seenFiles.contains dest || usedDirs.contains dest || seenParts.contains part || usedDirs.contains part

/-! ## 2. BUG-3: Pre-Fix Unbounded Suffix Annihilation & Post-Fix Pre-Shrunk Distinctness -/

private theorem dropWhile_id {p : Char → Bool} {s : Name} (h : ∀ c ∈ s, p c = false) : s.dropWhile p = s := by
  cases s with | nil => rfl | cons x _ => simp [List.dropWhile, h x List.mem_cons_self]
private theorem clean_posix_id {s : Name} (h : ∀ c ∈ s, c ≠ '/' ∧ isControlChar c = false) :
    ((trimBoth (· == '/') (s.filter fun c => !isControlChar c)).map fun c => if c == '/' then '_' else c) = s := by
  have hf : (s.filter fun c => !isControlChar c) = s := by
    induction s with | nil => rfl | cons x _ ih => simp [List.filter, (h x List.mem_cons_self).2, ih fun c hc => h c (List.mem_cons_of_mem x hc)]
  have htb : trimBoth (· == '/') s = s := by
    unfold trimBoth trimRight
    rw [dropWhile_id (fun c hc => beq_eq_false_iff_ne.mpr (h c hc).1), dropWhile_id (fun c hc => beq_eq_false_iff_ne.mpr (h c (List.mem_reverse.mp hc)).1), List.reverse_reverse]
  have hmap : ∀ l : Name, (∀ c ∈ l, c ≠ '/') → (l.map fun c => if c == '/' then '_' else c) = l := fun l hl => by
    induction l with | nil => rfl | cons x _ ih => simp only [List.map_cons, beq_eq_false_iff_ne.mpr (hl x List.mem_cons_self), Bool.false_eq_true, ↓reduceIte, ih fun c hc => hl c (List.mem_cons_of_mem x hc)]
  rw [hf, htb]; exact hmap s (fun c hc => (h c hc).1)
private theorem lastDotIdx_go_append_dot (a tail : Name) (idx : Nat) (best : Option Nat)
    (ha : ∀ c ∈ a, c ≠ '.') (ht : ∀ c ∈ tail, c ≠ '.') : lastDotIdx.go idx best (a ++ '.' :: tail) = some (idx + a.length) := by
  have hno : ∀ (s : Name) (i : Nat) (b : Option Nat), (∀ c ∈ s, c ≠ '.') → lastDotIdx.go i b s = b := fun s => by
    induction s with | nil => intro _ _ _; rfl | cons x _ ih => intro i b hx; simp [lastDotIdx.go, beq_eq_false_iff_ne.mpr (hx x List.mem_cons_self), ih _ _ fun c hc => hx c (List.mem_cons_of_mem x hc)]
  induction a generalizing idx best with
  | nil => simp [lastDotIdx.go, hno tail (idx + 1) (some idx) ht]
  | cons x _ ih => simp only [List.cons_append, lastDotIdx.go, beq_eq_false_iff_ne.mpr (ha x List.mem_cons_self), Bool.false_eq_true, ↓reduceIte]; rw [ih (idx + 1) best fun c hc => ha c (List.mem_cons_of_mem x hc)]; congr 1; simp only [List.length_cons]; omega
private theorem truncateUTF8_saturated (a b : Name) : truncateUTF8 (a ++ b) (byteLen a) = a := by
  induction a with
  | nil => cases b with | nil => rfl | cons c _ =>
      have hpos : 1 ≤ utf8ByteLen c := by unfold utf8ByteLen; split <;> (try split) <;> (try split) <;> omega
      simp only [List.nil_append, byteLen, truncateUTF8, show ¬ utf8ByteLen c ≤ 0 by omega, ↓reduceIte]
  | cons x _ ih => simp only [List.cons_append, byteLen, truncateUTF8, Nat.le_add_right, ↓reduceIte, Nat.add_sub_cancel_left]; exact congrArg (x :: ·) ih

private theorem bug3_general (base extTail suf : Name) (limit : Nat) (hlen : 3 ≤ base.length) (htail : extTail ≠ [])
    (hb_nd : ∀ c ∈ base, c ≠ '.') (hb_cl : ∀ c ∈ base, c ≠ '/' ∧ isControlChar c = false)
    (ht_cl : ∀ c ∈ extTail, c ≠ '.' ∧ c ≠ '/' ∧ isControlChar c = false)
    (hs_cl : ∀ c ∈ suf, c ≠ '.' ∧ c ≠ '/' ∧ isControlChar c = false)
    (hfull : byteLen base + byteLen ('.' :: extTail) = limit) :
    sanitizePOSIX (base ++ ('-' :: suf) ++ ('.' :: extTail)) limit = sanitizePOSIX (base ++ ('.' :: extTail)) limit := by
  have he_cl : ∀ c ∈ ('.' :: extTail), c ≠ '/' ∧ isControlChar c = false := fun c hc => by
    rcases List.mem_cons.mp hc with rfl | hm; decide; exact ⟨(ht_cl c hm).2.1, (ht_cl c hm).2.2⟩
  have hc1 : ∀ c ∈ (base ++ ('.' :: extTail)), c ≠ '/' ∧ isControlChar c = false := fun c hc => by
    rcases List.mem_append.mp hc with hb | he; exact hb_cl c hb; exact he_cl c he
  have hc2 : ∀ c ∈ (base ++ ('-' :: suf) ++ ('.' :: extTail)), c ≠ '/' ∧ isControlChar c = false := fun c hc => by
    rcases List.mem_append.mp hc with h1 | he
    · rcases List.mem_append.mp h1 with hb | hs; exact hb_cl c hb
      rcases List.mem_cons.mp hs with rfl | hm; decide; exact ⟨(hs_cl c hm).2.1, (hs_cl c hm).2.2⟩
    · exact he_cl c he
  have hne_et : ∀ s : Name, 3 ≤ s.length → isEmptyOrTraversal s = false := fun s hl => by
    unfold isEmptyOrTraversal; simp [Bool.or_eq_false_iff, beq_eq_false_iff_ne]
    exact ⟨⟨fun h => by simp [h] at hl, fun h => by simp [h] at hl⟩, fun h => by simp [h] at hl⟩
  have he_pos : 1 ≤ byteLen ('.' :: extTail) := by simp [byteLen, utf8ByteLen]
  have hlim_ne0 : (limit == 0) = false := beq_eq_false_iff_ne.mpr (by omega)
  have htr1 : truncateFileName (base ++ ('.' :: extTail)) limit = base ++ ('.' :: extTail) := by unfold truncateFileName; simp [hlim_ne0, byteLen_append, hfull]
  have hgt : ¬ byteLen (base ++ ('-' :: suf) ++ ('.' :: extTail)) ≤ limit := by
    rw [byteLen_append, byteLen_append]; have : 1 ≤ byteLen ('-' :: suf) := by simp [byteLen, utf8ByteLen]
    omega
  have hdot : lastDotIdx (base ++ ('-' :: suf) ++ ('.' :: extTail)) = some (base ++ ('-' :: suf)).length := by
    unfold lastDotIdx; rw [lastDotIdx_go_append_dot (base ++ ('-' :: suf)) extTail 0 none
      (fun c hc => by rcases List.mem_append.mp hc with hb | hs; exact hb_nd c hb; rcases List.mem_cons.mp hs with rfl | hm; decide; exact (hs_cl c hm).1) (fun c hc => (ht_cl c hc).1)]; simp
  have htr2 : truncateFileName (base ++ ('-' :: suf) ++ ('.' :: extTail)) limit = base ++ ('.' :: extTail) := by
    unfold truncateFileName; simp only [hlim_ne0, Bool.false_eq_true, ↓reduceIte, hgt, hdot]
    have ht_len : 1 ≤ extTail.length := by cases extTail with | nil => exact absurd rfl htail | cons _ _ => simp
    have hcond : (0 < (base ++ ('-' :: suf)).length && (base ++ ('-' :: suf)).length < (base ++ ('-' :: suf) ++ ('.' :: extTail)).length - 1) = true := by simp only [Bool.and_eq_true, decide_eq_true_eq, List.length_append, List.length_cons]; omega
    have hbl_base_pos : 1 ≤ byteLen base := by cases base with | nil => simp at hlen | cons c _ => have : 1 ≤ utf8ByteLen c := by unfold utf8ByteLen; split <;> (try split) <;> (try split) <;> omega
                                                                                                   simp only [byteLen]; omega
    have hbase_ne : (base != []) = true := by cases base with | nil => simp at hlen | cons _ _ => rfl
    simp only [hcond, ↓reduceIte, List.drop_left, List.take_left, show byteLen ('.' :: extTail) < limit by omega, show limit - byteLen ('.' :: extTail) = byteLen base by omega, truncateUTF8_saturated, hbase_ne]
  have hne1 : isEmptyOrTraversal (base ++ ('.' :: extTail)) = false := hne_et _ (by rw [List.length_append]; omega)
  have hne2 : isEmptyOrTraversal (base ++ ('-' :: suf) ++ ('.' :: extTail)) = false := hne_et _ (by rw [List.length_append, List.length_append]; omega)
  unfold sanitizePOSIX; dsimp only; rw [clean_posix_id hc1, clean_posix_id hc2, hne1, hne2]
  simp only [Bool.false_eq_true, ↓reduceIte, htr1, htr2, hne1]

/-- BUG-3 (Unbounded `∀ suf` witness): in pre-fix `dash/tracks.go`, `lang = "a"*240` saturates `limit = 250`,
    so `truncateFileName` annihilates EVERY clean dedup suffix `"-<idx>"` across all 9,999 iterations. -/
theorem bug3_dash_dedup_suffix_annihilated_forall (suf : Name)
    (hsuf_clean : ∀ c ∈ suf, c ≠ '.' ∧ c ≠ '/' ∧ isControlChar c = false) :
    let base : Name := "audio-".toList ++ List.replicate 240 'a'; let ext : Name := ".m4a".toList
    sanitizePOSIX (base ++ ('-' :: suf) ++ ext) 250 = sanitizePOSIX (base ++ ext) 250 := by
  have hbl_rep : ∀ (n : Nat), byteLen (List.replicate n 'a') = n := fun n => by
    induction n with | zero => rfl | succ k ih => simp [List.replicate, byteLen, utf8ByteLen, ih]; omega
  exact bug3_general ("audio-".toList ++ List.replicate 240 'a') "m4a".toList suf 250
    (by rw [List.length_append, List.length_replicate]; decide) (by decide)
    (fun c hc => by rcases List.mem_append.mp hc with h1 | h2; exact (by decide : ∀ x ∈ "audio-".toList, x ≠ '.') c h1; rw [List.eq_of_mem_replicate h2]; decide)
    (fun c hc => by rcases List.mem_append.mp hc with h1 | h2; exact (by decide : ∀ x ∈ "audio-".toList, x ≠ '/' ∧ isControlChar x = false) c h1; rw [List.eq_of_mem_replicate h2]; decide)
    (by decide) hsuf_clean (by rw [byteLen_append, hbl_rep]; decide)

private theorem getLast?_append_cons (a : Name) (x : Char) (b : Name) : (a ++ x :: b).getLast? = (x :: b).getLast? := by
  induction a with | nil => rfl | cons _ ys ih => cases h : ys ++ x :: b with | nil => cases ys <;> simp at h | cons _ _ => simpa [List.cons_append, h] using ih
private theorem byteLen_truncateUTF8_le (s : Name) (b : Nat) : byteLen (truncateUTF8 s b) ≤ b := by
  induction s generalizing b with | nil => simp [truncateUTF8, byteLen] | cons c _ ih => unfold truncateUTF8; split; (simp only [byteLen]; have := ih (b - utf8ByteLen c); omega); simp [byteLen]
private theorem byteLen_dropLast_le (s : Name) : byteLen s.dropLast ≤ byteLen s := by
  induction s with | nil => simp [byteLen] | cons x xs ih => cases xs with | nil => simp [byteLen] | cons _ _ => simp only [List.dropLast, byteLen] at ih ⊢; omega

/-- Post-fix BUG-3 theorem (`∀`): pre-shrinking with `guardSelf` before inserting mutually suffix-disjoint
    `')'`-terminated tags (e.g. `PathAlgConflict.conflictTag`) stays within `maxLeaf` and is strictly distinct. -/
theorem fix3_pre_shrunk_dedup_distinct (stem ext tag1 tag2 : Name) (maxLeaf : Nat)
    (hext : ext = [] ∨ (ext ≠ [] ∧ ext.getLast? ≠ some ')'))
    (ht1_last : tag1.getLast? = some ')') (ht2_last : tag2.getLast? = some ')')
    (ht1_bl : byteLen tag1 < maxLeaf) (ht2_bl : byteLen tag2 < maxLeaf) (hdisj : ∀ p1 p2, p1 ++ tag1 ≠ p2 ++ tag2) :
    byteLen (preShrunkDedup stem ext tag1 maxLeaf) ≤ maxLeaf ∧ byteLen (preShrunkDedup stem ext tag2 maxLeaf) ≤ maxLeaf ∧
    preShrunkDedup stem ext tag1 maxLeaf ≠ preShrunkDedup stem ext tag2 maxLeaf := by
  have hgl_ne : ∀ {x y : Name}, y ≠ [] → (x ++ y).getLast? = y.getLast? := fun {x y} hy => by cases y with | nil => exact absurd rfl hy | cons z zs => exact getLast?_append_cons x z zs
  have hgs : ∀ p tag tail base, byteLen p + byteLen tag + byteLen tail ≤ maxLeaf →
      byteLen (guardSelf p tag tail base) ≤ maxLeaf ∧ ∃ q, guardSelf p tag tail base = q ++ tag ++ tail := fun p tag tail base hle => by
    unfold guardSelf; split; exact ⟨by rw [byteLen_append, byteLen_append]; have := byteLen_dropLast_le p; omega, p.dropLast, rfl⟩
    exact ⟨by rw [byteLen_append, byteLen_append]; omega, p, rfl⟩
  have hshape : ∀ tag, byteLen tag < maxLeaf → byteLen (preShrunkDedup stem ext tag maxLeaf) ≤ maxLeaf ∧
      ((∃ p, preShrunkDedup stem ext tag maxLeaf = p ++ tag) ∨ (∃ p, preShrunkDedup stem ext tag maxLeaf = p ++ tag ++ ext ∧ ext ≠ [] ∧ ext.getLast? ≠ some ')')) := by
    intro tag hbl; unfold preShrunkDedup; dsimp only; split
    · rename_i hfit; refine ⟨by rw [byteLen_append, byteLen_append]; exact hfit, ?_⟩
      rcases hext with rfl | hi; exact Or.inl ⟨stem, by simp⟩; exact Or.inr ⟨stem, rfl, hi⟩
    · have hfb : byteLen (guardSelf (truncateUTF8 (stem ++ ext) (maxLeaf - byteLen tag)) tag [] (stem ++ ext)) ≤ maxLeaf ∧
          ∃ p, guardSelf (truncateUTF8 (stem ++ ext) (maxLeaf - byteLen tag)) tag [] (stem ++ ext) = p ++ tag := by
        have hb := byteLen_truncateUTF8_le (stem ++ ext) (maxLeaf - byteLen tag)
        rcases hgs (truncateUTF8 (stem ++ ext) (maxLeaf - byteLen tag)) tag [] (stem ++ ext) (by simp only [byteLen, Nat.add_zero]; omega) with ⟨h1, q, hq⟩
        exact ⟨h1, q, by simpa using hq⟩
      split
      · rename_i _ hex; simp only [Bool.and_eq_true, bne_iff_ne, decide_eq_true_eq] at hex
        rcases hext with rfl | hi; exact absurd rfl hex.1
        split
        · have hb := byteLen_truncateUTF8_le stem (maxLeaf - byteLen tag - byteLen ext)
          rcases hgs (truncateUTF8 stem (maxLeaf - byteLen tag - byteLen ext)) tag ext (stem ++ ext) (by omega) with ⟨h1, q, hq⟩
          exact ⟨h1, Or.inr ⟨q, hq, hi⟩⟩
        · exact ⟨hfb.1, Or.inl hfb.2⟩
      · exact ⟨hfb.1, Or.inl hfb.2⟩
  rcases hshape tag1 ht1_bl with ⟨hb1, hs1⟩; rcases hshape tag2 ht2_bl with ⟨hb2, hs2⟩; refine ⟨hb1, hb2, fun heq => ?_⟩
  have ht1_ne : tag1 ≠ [] := fun hn => by simp [hn] at ht1_last
  have ht2_ne : tag2 ≠ [] := fun hn => by simp [hn] at ht2_last
  rcases hs1 with ⟨p1, hc1⟩ | ⟨p1, hc1, hne1, hgl1⟩ <;> rcases hs2 with ⟨p2, hc2⟩ | ⟨p2, hc2, hne2, hgl2⟩
  · rw [hc1, hc2] at heq; exact hdisj p1 p2 heq
  · have h1 : (preShrunkDedup stem ext tag1 maxLeaf).getLast? = some ')' := by rw [hc1, hgl_ne ht1_ne, ht1_last]
    have h2 : (preShrunkDedup stem ext tag2 maxLeaf).getLast? = ext.getLast? := by rw [hc2, hgl_ne hne2]
    rw [heq, h2] at h1; exact hgl2 h1
  · have h2 : (preShrunkDedup stem ext tag2 maxLeaf).getLast? = some ')' := by rw [hc2, hgl_ne ht2_ne, ht2_last]
    have h1 : (preShrunkDedup stem ext tag1 maxLeaf).getLast? = ext.getLast? := by rw [hc1, hgl_ne hne1]
    rw [← heq, h1] at h2; exact hgl1 h2
  · rw [hc1, hc2] at heq; exact hdisj p1 p2 (List.append_cancel_right heq)

/-! ## 3. BUG-4A & BUG-4B Pre-Fix Falsification Witnesses -/

theorem bug4a_target_part_collision_corrupts_finalizer :
    let suf := ".part".toList; let t1 : RelPath := ["pkg".toList, "data.bin.part".toList]; let t2 : RelPath := ["pkg".toList, "data.bin".toList]
    let p1 := withSuffixRel t1 suf; let p2 := withSuffixRel t2 suf
    destOrPartCollidesOld t2 p2 [t1] [p1] [["pkg".toList]] = false ∧ t1 ≠ t2 ∧
    let after2 := diskRename (diskRename [(p1, "FILE1"), (p2, "FILE2")] p1 t1) p2 t2
    diskLookup after2 t1 = none ∧ diskLookup after2 t2 = some "FILE1" := by decide
theorem bug4b_torrent_win_trailing_dot_file_dir_collision :
    let raw1 : RelPath := ["pkg".toList, "sub".toList, "a.txt".toList]; let raw2 : RelPath := ["pkg".toList, "sub.".toList]
    let d1 := sanitizeTorrentDest raw1 ".part".toList 255 true; let d2 := sanitizeTorrentDest raw2 ".part".toList 255 true
    raw2 ∉ dirPrefixes raw1 ∧ d1 ≠ d2 ∧ d2 ∈ dirPrefixes d1 := by decide
theorem bug4b_torrent_truncation_file_dir_collision :
    let raw1 : RelPath := ["pkg".toList, "aaaaaaaaaaa".toList, "a.txt".toList]; let raw2 : RelPath := ["pkg".toList, "aaaaaaaaaaaaaaaa".toList]
    let d1 := sanitizeTorrentDest raw1 ".part".toList 16 false; let d2 := sanitizeTorrentDest raw2 ".part".toList 16 false
    raw2 ∉ dirPrefixes raw1 ∧ d1 ≠ d2 ∧ d2 ∈ dirPrefixes d1 := by decide

/-! ## 4. Post-Fix Universal Multi-File Disjointness & Finalizer Preservation (`∀`) -/

def allocPass2 (suf : Name) (occupied : List RelPath) : List RelPath → Option (List (RelPath × RelPath))
  | [] => some []
  | t :: rest =>
    let p := withSuffixRel t suf
    if occupied.contains t || occupied.contains p then none
    else match allocPass2 suf (p :: t :: occupied) rest with | none => none | some out => some ((t, p) :: out)

private theorem withSuffixRel_ne_self {t : RelPath} {suf : Name} (ht : t ≠ []) (hs : suf ≠ []) : withSuffixRel t suf ≠ t := by
  unfold withSuffixRel; cases hr : t.reverse with
  | nil => exact absurd (List.reverse_eq_nil_iff.mp hr) ht
  | cons leaf revP =>
    have hteq : t = revP.reverse ++ [leaf] := by simpa [List.reverse_reverse] using congrArg List.reverse hr
    intro heq; rw [hteq] at heq
    have hsng := List.append_cancel_left heq; simp only [List.cons.injEq, and_true] at hsng
    have hlen := congrArg List.length hsng; simp only [List.length_append] at hlen
    cases suf with | nil => exact absurd rfl hs | cons _ _ => simp at hlen

private theorem allocPass2_inv (suf : Name) (occupied chosen : List RelPath) {entries : List (RelPath × RelPath)}
    (hsuf : suf ≠ []) (hne : ∀ t ∈ chosen, t ≠ []) (h : allocPass2 suf occupied chosen = some entries) :
    entries.map Prod.fst = chosen ∧ (∀ e ∈ entries, e.1 ∉ occupied ∧ e.2 ∉ occupied) ∧
    (entries.map Prod.fst).Nodup ∧ (entries.map Prod.snd).Nodup ∧ (∀ e1 ∈ entries, ∀ e2 ∈ entries, e1.1 ≠ e2.2) := by
  induction chosen generalizing occupied entries with
  | nil => simp [allocPass2] at h; subst h; simp
  | cons t rest ih =>
    unfold allocPass2 at h; dsimp only at h; split at h; cases h
    rename_i hnc; simp only [Bool.or_eq_true, List.contains_eq_mem, decide_eq_true_eq, not_or] at hnc
    cases hrec : allocPass2 suf (withSuffixRel t suf :: t :: occupied) rest with
    | none => simp [hrec] at h
    | some out =>
      simp only [hrec, Option.some.injEq] at h; subst h
      rcases ih (withSuffixRel t suf :: t :: occupied) (fun x hx => hne x (List.mem_cons_of_mem t hx)) hrec with ⟨hmap, hout_occ, hnd1, hnd2, hdisj⟩
      have htp : withSuffixRel t suf ≠ t := withSuffixRel_ne_self (hne t List.mem_cons_self) hsuf
      refine ⟨by simp [hmap], fun e he => ?_,
        List.nodup_cons.mpr ⟨fun hm => by rcases List.mem_map.mp hm with ⟨e, he, hte⟩; exact (hout_occ e he).1 (by rw [hte]; exact List.mem_cons_of_mem _ List.mem_cons_self), hnd1⟩,
        List.nodup_cons.mpr ⟨fun hm => by rcases List.mem_map.mp hm with ⟨e, he, hpe⟩; exact (hout_occ e he).2 (by rw [hpe]; exact List.mem_cons_self), hnd2⟩,
        fun e1 he1 e2 he2 => ?_⟩
      · rcases List.mem_cons.mp he with rfl | hm; exact hnc
        exact ⟨fun ho => (hout_occ e hm).1 (List.mem_cons_of_mem _ (List.mem_cons_of_mem _ ho)), fun ho => (hout_occ e hm).2 (List.mem_cons_of_mem _ (List.mem_cons_of_mem _ ho))⟩
      · rcases List.mem_cons.mp he1 with rfl | h1 <;> rcases List.mem_cons.mp he2 with rfl | h2
        · exact htp.symm
        · intro heq; exact (hout_occ e2 h2).2 (by rw [← heq]; exact List.mem_cons_of_mem _ List.mem_cons_self)
        · intro heq; exact (hout_occ e1 h1).1 (by rw [heq]; exact List.mem_cons_self)
        · exact hdisj e1 h1 e2 h2

/-- Universal 2-Pass layout disjointness theorem (`∀`): guarantees pairwise distinct targets & parts,
    `Targets ∩ Parts = ∅`, `Targets ∩ DirPrefixes = ∅`, and `Parts ∩ DirPrefixes = ∅`. -/
theorem fix4_unified_occupied_disjoint (suf : Name) (usedDirs chosen : List RelPath) {entries : List (RelPath × RelPath)}
    (hsuf : suf ≠ []) (hne : ∀ t ∈ chosen, t ≠ []) (hdirs : ∀ t ∈ chosen, ∀ d ∈ dirPrefixes t, d ∈ usedDirs)
    (h : allocPass2 suf usedDirs chosen = some entries) :
    (entries.map Prod.fst).Nodup ∧ (entries.map Prod.snd).Nodup ∧ (∀ e1 ∈ entries, ∀ e2 ∈ entries, e1.1 ≠ e2.2) ∧
    (∀ e1 ∈ entries, ∀ e2 ∈ entries, e1.1 ∉ dirPrefixes e2.1) ∧ (∀ e1 ∈ entries, ∀ e2 ∈ entries, e1.2 ∉ dirPrefixes e2.1) := by
  rcases allocPass2_inv suf usedDirs chosen hsuf hne h with ⟨hmap, hocc, hnd1, hnd2, hdisj⟩
  have hmem_ch : ∀ e ∈ entries, e.1 ∈ chosen := fun e he => hmap ▸ List.mem_map_of_mem he
  exact ⟨hnd1, hnd2, hdisj, fun e1 he1 e2 he2 hd => (hocc e1 he1).1 (hdirs e2.1 (hmem_ch e2 he2) e1.1 hd),
    fun e1 he1 e2 he2 hd => (hocc e1 he1).2 (hdirs e2.1 (hmem_ch e2 he2) e1.2 hd)⟩

structure CommitItem where
  part : RelPath
  target : RelPath
  payload : String
  deriving DecidableEq

def execRenames (d : DiskState) : List CommitItem → DiskState
  | [] => d | it :: rest => execRenames (diskRename d it.part it.target) rest
def TopoSafe : List CommitItem → Prop
  | [] => True | it :: rest => it.part ≠ it.target ∧ (∀ r ∈ rest, it.target ≠ r.part) ∧ TopoSafe rest

private theorem diskLookup_remove_eq (d : DiskState) (p : RelPath) : diskLookup (diskRemove d p) p = none := by
  induction d with | nil => rfl | cons kv _ ih =>
    by_cases heq : kv.1 = p
    · simp only [diskRemove, List.filter_cons, heq, bne_self_eq_false, Bool.false_eq_true, ↓reduceIte]; exact ih
    · simp only [diskRemove, List.filter_cons, bne_iff_ne.mpr heq, ↓reduceIte, diskLookup, beq_eq_false_iff_ne.mpr heq, Bool.false_eq_true]; exact ih
private theorem diskLookup_remove_ne (d : DiskState) {p q : RelPath} (h : q ≠ p) : diskLookup (diskRemove d p) q = diskLookup d q := by
  induction d with | nil => rfl | cons kv _ ih =>
    by_cases heq : kv.1 = p
    · simp only [diskRemove, List.filter_cons, heq, bne_self_eq_false, Bool.false_eq_true, ↓reduceIte, diskLookup, beq_eq_false_iff_ne.mpr h.symm]; exact ih
    · simp only [diskRemove, List.filter_cons, bne_iff_ne.mpr heq, ↓reduceIte, diskLookup]; split; rfl; exact ih
private theorem diskLookup_rename_other {d : DiskState} {src dst q : RelPath} (hs : q ≠ src) (hd : q ≠ dst) :
    diskLookup (diskRename d src dst) q = diskLookup d q := by
  unfold diskRename; cases diskLookup d src with | none => rfl | some _ => simp [diskPut, diskLookup, beq_eq_false_iff_ne.mpr hd.symm, diskLookup_remove_ne _ hd, diskLookup_remove_ne _ hs]
private theorem execRenames_preserves_untouched (d : DiskState) (items : List CommitItem) (q : RelPath)
    (h : ∀ it ∈ items, q ≠ it.part ∧ q ≠ it.target) : diskLookup (execRenames d items) q = diskLookup d q := by
  induction items generalizing d with | nil => rfl | cons it _ ih => have h1 := h it List.mem_cons_self; rw [execRenames, ih _ fun r hr => h r (List.mem_cons_of_mem it hr), diskLookup_rename_other h1.1 h1.2]

/-- Universal topological Finalizer safety (`∀`): executing in `TopoSafe` order (`orderSameDirPlans`)
    preserves every file's payload even on legacy tasks with multi-hop `t_i = p_j` chains. -/
theorem fix4_finalizer_topological_order_safe (d : DiskState) (items : List CommitItem)
    (hinit : ∀ it ∈ items, diskLookup d it.part = some it.payload)
    (htgt : (items.map CommitItem.target).Nodup) (hpart : (items.map CommitItem.part).Nodup) (htopo : TopoSafe items) :
    ∀ it ∈ items, diskLookup (execRenames d items) it.target = some it.payload := by
  induction items generalizing d with
  | nil => intro _ hm; cases hm
  | cons it rest ih =>
    rcases htopo with ⟨_, hno_clobber, htopo_rest⟩
    rcases List.nodup_cons.mp htgt with ⟨htgt_fresh, htgt_rest⟩; rcases List.nodup_cons.mp hpart with ⟨hpart_fresh, hpart_rest⟩
    have hit_src : diskLookup d it.part = some it.payload := hinit it List.mem_cons_self
    have hrest_init : ∀ r ∈ rest, diskLookup (diskRename d it.part it.target) r.part = some r.payload := fun r hr => by
      have hp : r.part ≠ it.part := fun heq => hpart_fresh (heq ▸ List.mem_map_of_mem (f := CommitItem.part) hr)
      rw [diskLookup_rename_other hp (hno_clobber r hr).symm]; exact hinit r (List.mem_cons_of_mem it hr)
    intro x hx; rcases List.mem_cons.mp hx with rfl | hrx
    · rw [execRenames, execRenames_preserves_untouched _ rest x.target (fun r hr => ⟨hno_clobber r hr, fun heq => htgt_fresh (heq ▸ List.mem_map_of_mem (f := CommitItem.target) hr)⟩)]
      simp [diskRename, hit_src, diskPut, diskLookup]
    · exact ih (diskRename d it.part it.target) hrest_init htgt_rest hpart_rest htopo_rest x hrx

/-- Universal Finalizer payload preservation & `.part` cleanup (`∀`): whenever `Targets ∩ Parts = ∅`,
    arbitrary-order sequential `diskRename` preserves every payload and cleans up every `.part` source. -/
theorem fix4_finalizer_preserves_all_payloads (d : DiskState) (items : List CommitItem)
    (hinit : ∀ it ∈ items, diskLookup d it.part = some it.payload)
    (htgt : (items.map CommitItem.target).Nodup) (hpart : (items.map CommitItem.part).Nodup)
    (hdisj : ∀ a ∈ items, ∀ b ∈ items, a.target ≠ b.part) :
    (∀ it ∈ items, diskLookup (execRenames d items) it.target = some it.payload) ∧
    (∀ it ∈ items, diskLookup (execRenames d items) it.part = none) := by
  have htopo : ∀ l : List CommitItem, (∀ a ∈ l, ∀ b ∈ l, a.target ≠ b.part) → TopoSafe l := fun l => by
    induction l with | nil => intro _; trivial | cons x _ ih => intro hd; exact ⟨(hd x List.mem_cons_self x List.mem_cons_self).symm,
      fun r hr => hd x List.mem_cons_self r (List.mem_cons_of_mem x hr), ih fun a ha b hb => hd a (List.mem_cons_of_mem x ha) b (List.mem_cons_of_mem x hb)⟩
  refine ⟨fix4_finalizer_topological_order_safe d items hinit htgt hpart (htopo items hdisj), ?_⟩
  induction items generalizing d with
  | nil => intro _ hm; cases hm
  | cons it rest ih =>
    rcases List.nodup_cons.mp htgt with ⟨_, htgt_rest⟩; rcases List.nodup_cons.mp hpart with ⟨hpart_fresh, hpart_rest⟩
    have hit_src := hinit it List.mem_cons_self; have hself : it.part ≠ it.target := (hdisj it List.mem_cons_self it List.mem_cons_self).symm
    have hrest_init : ∀ r ∈ rest, diskLookup (diskRename d it.part it.target) r.part = some r.payload := fun r hr => by
      have hp : r.part ≠ it.part := fun heq => hpart_fresh (heq ▸ List.mem_map_of_mem (f := CommitItem.part) hr)
      rw [diskLookup_rename_other hp (hdisj it List.mem_cons_self r (List.mem_cons_of_mem it hr)).symm]; exact hinit r (List.mem_cons_of_mem it hr)
    intro x hx; rcases List.mem_cons.mp hx with rfl | hrx
    · rw [execRenames, execRenames_preserves_untouched _ rest x.part (fun r hr =>
        ⟨fun heq => hpart_fresh (heq.symm ▸ List.mem_map_of_mem (f := CommitItem.part) hr), (hdisj r (List.mem_cons_of_mem x hr) x List.mem_cons_self).symm⟩)]
      simp [diskRename, hit_src, diskPut, diskLookup, beq_eq_false_iff_ne.mpr hself.symm, diskLookup_remove_ne _ hself, diskLookup_remove_eq]
    · exact ih (diskRename d it.part it.target) hrest_init htgt_rest hpart_rest
        (fun a ha b hb => hdisj a (List.mem_cons_of_mem it ha) b (List.mem_cons_of_mem it hb)) x hrx

#print axioms bug3_dash_dedup_suffix_annihilated_forall
#print axioms fix3_pre_shrunk_dedup_distinct
#print axioms bug4a_target_part_collision_corrupts_finalizer
#print axioms bug4b_torrent_win_trailing_dot_file_dir_collision
#print axioms bug4b_torrent_truncation_file_dir_collision
#print axioms fix4_unified_occupied_disjoint
#print axioms fix4_finalizer_topological_order_safe
#print axioms fix4_finalizer_preserves_all_payloads

end PathAlgMultiFile
