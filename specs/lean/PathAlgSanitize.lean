/-!
# PathAlgSanitize: POSIX & Windows Filename Sanitization, Truncation & Reserved-Name Soundness

Pure-stdlib Lean 4 formal specification (L0) for `core/domain/pathalg/{sanitize.go,component.go,errors.go}`.
Anchored Go regression tests:
- `core/domain/pathalg/pathalg_test.go` (`"CON" + strings.Repeat(" ", 260) + "x"`, `TestSanitizeFileNameWithMaxBytesForPartBudget`)
- `core/domain/pathalg/fuzz_test.go` (`FuzzValidateAndSanitizePOSIX`, `FuzzValidateAndSanitizeWindows`)
-/

namespace PathAlgSanitize

abbrev Name := List Char
def maxComponentBytes : Nat := 255
def defaultSanitizedName : Name := "download".toList

/-! ## 1. UTF-8 Byte Length, ASCII Folding & Independent Validity Predicates -/

def utf8ByteLen (c : Char) : Nat :=
  if c.toNat < 0x80 then 1 else if c.toNat < 0x800 then 2 else if c.toNat < 0x10000 then 3 else 4

def byteLen : Name → Nat
  | [] => 0
  | c :: cs => utf8ByteLen c + byteLen cs

theorem byteLen_append (a b : Name) : byteLen (a ++ b) = byteLen a + byteLen b := by
  induction a with
  | nil => simp [byteLen]
  | cons c cs ih => simp [byteLen, ih, Nat.add_assoc]

def isControlChar (c : Char) : Bool := c.toNat < 0x20 || c.toNat == 0x7F
def isWinForbidden (c : Char) : Bool :=
  c == '\\' || c == '<' || c == '>' || c == ':' || c == '"' || c == '|' || c == '?' || c == '*'
def toASCIIUpper (c : Char) : Char :=
  if 97 ≤ c.toNat && c.toNat ≤ 122 then Char.ofNat (c.toNat - 32) else c
def trimRight (p : Char → Bool) (s : Name) : Name := (s.reverse.dropWhile p).reverse
def trimBoth (p : Char → Bool) (s : Name) : Name := trimRight p (s.dropWhile p)
def trimWinTail (s : Name) : Name := trimRight (fun c => c == '.' || c == ' ') s
def isEmptyOrTraversal (s : Name) : Bool := s == [] || s == ['.'] || s == ['.', '.']

/-- Matches `core/domain/pathalg/component.go:isWindowsReservedName` with strict ASCII case folding. -/
def isWinReservedName (s : Name) : Bool :=
  let stem := trimRight (· == ' ') (s.takeWhile (· != '.'))
  let folded := stem.map toASCIIUpper
  if folded == "CON".toList || folded == "PRN".toList || folded == "AUX".toList ||
     folded == "NUL".toList || folded == "CONIN$".toList || folded == "CONOUT$".toList then true
  else
    match folded with
    | [c1, c2, c3, d] =>
      ([c1, c2, c3] == "COM".toList || [c1, c2, c3] == "LPT".toList) &&
        ((49 ≤ d.toNat && d.toNat ≤ 57) || d.toNat == 0x00B9 || d.toNat == 0x00B2 || d.toNat == 0x00B3)
    | _ => false

/-- Independent POSIX component validity predicate (`component.go:validateUniversalComponent`). -/
def ValidPOSIX (limit : Nat) (s : Name) : Prop :=
  s ≠ [] ∧ s ≠ ['.'] ∧ s ≠ ['.', '.'] ∧
  (∀ c ∈ s, c ≠ '/' ∧ isControlChar c = false) ∧ byteLen s ≤ limit

/-- Independent Windows component validity predicate (`component.go:validateWindowsComponent`). -/
def ValidWindows (limit : Nat) (s : Name) : Prop :=
  ValidPOSIX limit s ∧ (∀ c ∈ s, isWinForbidden c = false) ∧
  (∀ c, s.getLast? = some c → c ≠ '.' ∧ c ≠ ' ') ∧ isWinReservedName s = false

/-! ## 2. Go Pipeline Models (`sanitize.go`) -/

def fallbackName (limit : Nat) : Name := defaultSanitizedName.take limit
def stripControl (s : Name) : Name := s.filter (fun c => !isControlChar c)
def replaceSlash (s : Name) : Name := s.map (fun c => if c == '/' then '_' else c)
def replaceWinIllegal (s : Name) : Name := s.map (fun c => if c == '/' || isWinForbidden c then '_' else c)

/-- Exact UTF-8 rune-boundary prefix truncation (`truncateUTF8`). -/
def truncateUTF8 : Name → Nat → Name
  | [], _ => []
  | c :: cs, budget => if utf8ByteLen c ≤ budget then c :: truncateUTF8 cs (budget - utf8ByteLen c) else []

def lastDotIdx (s : Name) : Option Nat :=
  let rec go (idx : Nat) (best : Option Nat) : Name → Option Nat
    | [] => best
    | c :: cs => go (idx + 1) (if c == '.' then some idx else best) cs
  go 0 none s

/-- Exact extension-preserving truncation (`sanitize.go:truncateFileName`). -/
def truncateFileName (s : Name) (maxB : Nat) : Name :=
  if maxB == 0 then []
  else if byteLen s ≤ maxB then s
  else
    match lastDotIdx s with
    | some dot =>
      if 0 < dot && dot < s.length - 1 then
        let ext := s.drop dot
        if byteLen ext < maxB then
          let pfx := truncateUTF8 (s.take dot) (maxB - byteLen ext)
          if pfx != [] then pfx ++ ext else truncateUTF8 s maxB
        else truncateUTF8 s maxB
      else truncateUTF8 s maxB
    | none => truncateUTF8 s maxB

def sanitizePOSIX (raw : Name) (limit : Nat) : Name :=
  let cleaned := replaceSlash (trimBoth (· == '/') (stripControl raw))
  if isEmptyOrTraversal cleaned then fallbackName limit
  else
    let trunc := truncateFileName cleaned limit
    if isEmptyOrTraversal trunc then fallbackName limit else trunc

def winCleanBase (raw : Name) : Name :=
  trimWinTail (replaceWinIllegal (trimBoth (fun c => c == '/' || c == '\\') (stripControl raw)))

/-- Pre-fix vulnerable Windows sanitizer: omits the post-truncation re-trim & re-check (`sanitize.go:63-74`). -/
def sanitizeWindowsOld (raw : Name) (limit : Nat) : Name :=
  let cleaned := winCleanBase raw
  if isEmptyOrTraversal cleaned then fallbackName limit
  else truncateFileName (if isWinReservedName cleaned then '_' :: cleaned else cleaned) limit

/-- Post-truncation Windows second pass (`sanitize.go:63-74`). -/
def winPostTruncGuard (guarded : Name) (limit : Nat) : Name :=
  let trunc := trimWinTail (truncateFileName guarded limit)
  if isEmptyOrTraversal trunc then fallbackName limit
  else if isWinReservedName trunc then
    let reGuarded := trimWinTail ('_' :: truncateFileName trunc (limit - 1))
    if isEmptyOrTraversal reGuarded then fallbackName limit else reGuarded
  else trunc

/-- Post-fix two-pass Windows sanitizer matching `sanitize.go:50-75`. -/
def sanitizeWindows (raw : Name) (limit : Nat) : Name :=
  let cleaned := winCleanBase raw
  if isEmptyOrTraversal cleaned then fallbackName limit
  else winPostTruncGuard (if isWinReservedName cleaned then '_' :: cleaned else cleaned) limit

/-! ## 3. Pre-Fix Falsification Counterexamples -/

/-- Counterexample anchored to `core/domain/pathalg/pathalg_test.go:555` (`"CON" + spaces + "x"`):
    truncating at `limit = 16` cuts off `'x'`, leaving trailing spaces (invalid on Windows),
    and even naive post-trimming exposes the reserved DOS device name `"CON"`,
    whereas two-pass `sanitizeWindows` produces `"_CON"`. -/
theorem prefix_truncation_exposes_reserved_con :
    let raw : Name := "CON".toList ++ List.replicate 16 ' ' ++ ['x']
    ¬ ValidWindows 16 (sanitizeWindowsOld raw 16) ∧
    ¬ ValidWindows 16 (trimWinTail (sanitizeWindowsOld raw 16)) ∧
    sanitizeWindows raw 16 = "_CON".toList := by
  refine ⟨?_, ?_, by decide⟩
  · intro h
    have hlast : (sanitizeWindowsOld ("CON".toList ++ List.replicate 16 ' ' ++ ['x']) 16).getLast? = some ' ' := by decide
    exact (h.2.2.1 ' ' hlast).2 rfl
  · intro h
    have hres : isWinReservedName (trimWinTail (sanitizeWindowsOld ("CON".toList ++ List.replicate 16 ' ' ++ ['x']) 16)) = true := by decide
    have hfalse := h.2.2.2; rw [hres] at hfalse; cases hfalse

/-- Second falsification witness: when an oversized extension (`len ≥ limit`) prevents extension preservation,
    single-pass truncation of `'a' + dots + ".abcdefghijklmno"` cuts into the dots leaving a trailing `'.'`. -/
theorem prefix_truncation_exposes_trailing_dot :
    let raw : Name := 'a' :: List.replicate 15 '.' ++ ".abcdefghijklmno".toList
    ¬ ValidWindows 16 (sanitizeWindowsOld raw 16) ∧
    sanitizeWindows raw 16 = ['a'] := by
  refine ⟨?_, by decide⟩
  intro h
  have hlast : (sanitizeWindowsOld ('a' :: List.replicate 15 '.' ++ ".abcdefghijklmno".toList) 16).getLast? = some '.' := by decide
  exact (h.2.2.1 '.' hlast).1 rfl

/-! ## 4. Structural Preservation Lemmas -/

private theorem mem_dropWhile {p : Char → Bool} {s : Name} {c : Char} (h : c ∈ s.dropWhile p) : c ∈ s := by
  induction s with
  | nil => simp at h
  | cons x xs ih => simp only [List.dropWhile] at h; split at h; exact List.mem_cons_of_mem x (ih h); exact h

private theorem mem_trimRight {p : Char → Bool} {s : Name} {c : Char} (h : c ∈ trimRight p s) : c ∈ s := by
  unfold trimRight at h; rw [List.mem_reverse] at h; exact List.mem_reverse.mp (mem_dropWhile h)

private theorem mem_trimBoth {p : Char → Bool} {s : Name} {c : Char} (h : c ∈ trimBoth p s) : c ∈ s :=
  mem_dropWhile (mem_trimRight h)

private theorem byteLen_dropWhile_le (p : Char → Bool) (s : Name) : byteLen (s.dropWhile p) ≤ byteLen s := by
  induction s with
  | nil => simp [byteLen]
  | cons x xs ih => simp only [List.dropWhile]; split; (simp only [byteLen]; omega); exact Nat.le_refl _

private theorem byteLen_reverse (s : Name) : byteLen s.reverse = byteLen s := by
  induction s with
  | nil => simp [byteLen]
  | cons x xs ih => simp only [List.reverse_cons, byteLen_append, ih, byteLen]; omega

private theorem byteLen_trimRight_le (p : Char → Bool) (s : Name) : byteLen (trimRight p s) ≤ byteLen s := by
  unfold trimRight; rw [byteLen_reverse]
  have h := byteLen_dropWhile_le p s.reverse; rw [byteLen_reverse] at h; exact h

private theorem dropWhile_head_false {p : Char → Bool} {s : Name} {c : Char} {rest : Name}
    (h : s.dropWhile p = c :: rest) : p c = false := by
  induction s with
  | nil => simp at h
  | cons x xs ih =>
    simp only [List.dropWhile] at h
    cases hpx : p x with
    | true => simp [hpx] at h; exact ih h
    | false => simp [hpx] at h; rcases h with ⟨rfl, _⟩; exact hpx

private theorem trimRight_last_false {p : Char → Bool} {s : Name} {c : Char}
    (h : (trimRight p s).getLast? = some c) : p c = false := by
  unfold trimRight at h; rw [List.getLast?_reverse] at h
  cases hdw : s.reverse.dropWhile p with
  | nil => simp [hdw] at h
  | cons x xs => simp [hdw] at h; subst h; exact dropWhile_head_false hdw

private theorem mem_truncateUTF8 {s : Name} {b : Nat} {c : Char} (h : c ∈ truncateUTF8 s b) : c ∈ s := by
  induction s generalizing b with
  | nil => simp [truncateUTF8] at h
  | cons x xs ih =>
    unfold truncateUTF8 at h
    split at h
    · rcases List.mem_cons.mp h with rfl | hm; exact List.mem_cons_self; exact List.mem_cons_of_mem x (ih hm)
    · simp at h

private theorem byteLen_truncateUTF8_le (s : Name) (b : Nat) : byteLen (truncateUTF8 s b) ≤ b := by
  induction s generalizing b with
  | nil => simp [truncateUTF8, byteLen]
  | cons x xs ih =>
    unfold truncateUTF8
    split
    · rename_i hle; simp only [byteLen]; have hrec := ih (b - utf8ByteLen x); omega
    · simp [byteLen]

private theorem mem_truncateFileName {s : Name} {b : Nat} {c : Char} (h : c ∈ truncateFileName s b) : c ∈ s := by
  unfold truncateFileName at h
  split at h
  · simp at h
  · split at h
    · exact h
    · cases hdot : lastDotIdx s with
      | none => simp only [hdot] at h; exact mem_truncateUTF8 h
      | some dot =>
        simp only [hdot] at h
        split at h
        · split at h
          · split at h
            · rcases List.mem_append.mp h with h1 | h2
              · exact List.mem_of_mem_take (mem_truncateUTF8 h1)
              · exact List.mem_of_mem_drop h2
            · exact mem_truncateUTF8 h
          · exact mem_truncateUTF8 h
        · exact mem_truncateUTF8 h

private theorem byteLen_truncateFileName_le (s : Name) (b : Nat) : byteLen (truncateFileName s b) ≤ b := by
  unfold truncateFileName
  split
  · simp [byteLen]
  · split
    · assumption
    · cases lastDotIdx s with
      | none => exact byteLen_truncateUTF8_le s b
      | some dot =>
        simp only
        split
        · split
          · rename_i _ hext
            split
            · rw [byteLen_append]; have hp := byteLen_truncateUTF8_le (s.take dot) (b - byteLen (s.drop dot)); omega
            · exact byteLen_truncateUTF8_le s b
          · exact byteLen_truncateUTF8_le s b
        · exact byteLen_truncateUTF8_le s b

private theorem trimRight_preserves_head {p : Char → Bool} {c : Char} (hpc : p c = false) (s : Name) :
    ∃ t, trimRight p (c :: s) = c :: t := by
  unfold trimRight
  have hrev : (c :: s).reverse = s.reverse ++ [c] := by simp
  rw [hrev]
  have aux : ∀ xs : Name, ∃ t, ((xs ++ [c]).dropWhile p).reverse = c :: t := by
    intro xs
    induction xs with
    | nil => refine ⟨[], ?_⟩; simp [hpc]
    | cons y ys ih =>
      simp only [List.cons_append, List.dropWhile]
      cases hpy : p y with
      | true => exact ih
      | false => simp only [List.reverse_cons, List.reverse_append]; exact ⟨ys.reverse ++ [y], rfl⟩
  exact aux s.reverse

private theorem isWinReservedName_underscore (s : Name) : isWinReservedName ('_' :: s) = false := by
  unfold isWinReservedName
  have htake : ('_' :: s).takeWhile (· != '.') = '_' :: s.takeWhile (· != '.') := by simp [List.takeWhile]
  rw [htake]
  rcases trimRight_preserves_head (p := (· == ' ')) (c := '_') (by decide) (s.takeWhile (· != '.')) with ⟨t, ht⟩
  rw [ht]
  have hup : toASCIIUpper '_' = '_' := by decide
  simp only [List.map_cons, hup]
  cases t with
  | nil => decide
  | cons a t1 =>
    cases t1 with | nil => simp | cons b t2 => cases t2 with | nil => simp | cons c t3 => cases t3 <;> simp

private theorem fallbackName_valid_windows (limit : Nat) (hlo : 1 ≤ limit) :
    ValidWindows limit (fallbackName limit) := by
  unfold fallbackName defaultSanitizedName
  have hcases : limit = 1 ∨ limit = 2 ∨ limit = 3 ∨ limit = 4 ∨ limit = 5 ∨ limit = 6 ∨ limit = 7 ∨ 8 ≤ limit := by omega
  rcases hcases with rfl | rfl | rfl | rfl | rfl | rfl | rfl | h8
  case inr.inr.inr.inr.inr.inr.inr =>
    rw [List.take_of_length_le (by simp; omega)]
    have hbl : byteLen "download".toList = 8 := by decide
    exact ⟨⟨by decide, by decide, by decide, by decide, by omega⟩, by decide, by decide, by decide⟩
  all_goals exact ⟨⟨by decide, by decide, by decide, by decide, by decide⟩, by decide, by decide, by decide⟩

private theorem not_empty_or_traversal {s : Name} (h : ¬ isEmptyOrTraversal s = true) :
    s ≠ [] ∧ s ≠ ['.'] ∧ s ≠ ['.', '.'] := by
  have hf := Bool.eq_false_iff.mpr h
  unfold isEmptyOrTraversal at hf
  simp only [Bool.or_eq_false_iff, beq_eq_false_iff_ne] at hf
  exact ⟨hf.1.1, hf.1.2, hf.2⟩

private theorem winPostTruncGuard_sound (guarded : Name) (limit : Nat) (hlo : 1 ≤ limit)
    (hchars : ∀ c ∈ guarded, c ≠ '/' ∧ isControlChar c = false ∧ isWinForbidden c = false) :
    ValidWindows limit (winPostTruncGuard guarded limit) := by
  unfold winPostTruncGuard; dsimp only
  split
  · exact fallbackName_valid_windows limit hlo
  · rename_i hne1
    split
    · split
      · exact fallbackName_valid_windows limit hlo
      · rename_i _ hne2
        have ⟨h1, h2, h3⟩ := not_empty_or_traversal hne2
        have hch : ∀ c ∈ trimWinTail ('_' :: truncateFileName (trimWinTail (truncateFileName guarded limit)) (limit - 1)),
            c ≠ '/' ∧ isControlChar c = false ∧ isWinForbidden c = false := by
          intro c hc
          rcases List.mem_cons.mp (mem_trimRight hc) with rfl | hm
          · exact ⟨by decide, by decide, by decide⟩
          · exact hchars c (mem_truncateFileName (mem_trimRight (mem_truncateFileName hm)))
        refine ⟨⟨h1, h2, h3, fun c hc => ⟨(hch c hc).1, (hch c hc).2.1⟩, ?_⟩, fun c hc => (hch c hc).2.2, ?_, ?_⟩
        · have htr := byteLen_trimRight_le (fun c => c == '.' || c == ' ') ('_' :: truncateFileName (trimWinTail (truncateFileName guarded limit)) (limit - 1))
          have hbl := byteLen_truncateFileName_le (trimWinTail (truncateFileName guarded limit)) (limit - 1)
          have hu : utf8ByteLen '_' = 1 := by decide
          unfold trimWinTail at htr hbl ⊢
          simp only [byteLen, hu] at htr; omega
        · intro c hlast
          have hlt := trimRight_last_false hlast
          simp only [Bool.or_eq_false_iff, beq_eq_false_iff_ne] at hlt; exact hlt
        · unfold trimWinTail
          rcases trimRight_preserves_head (p := fun c => c == '.' || c == ' ') (c := '_') (by decide) _ with ⟨t, ht⟩
          rw [ht]; exact isWinReservedName_underscore t
    · rename_i hnotres
      have ⟨h1, h2, h3⟩ := not_empty_or_traversal hne1
      have hch : ∀ c ∈ trimWinTail (truncateFileName guarded limit),
          c ≠ '/' ∧ isControlChar c = false ∧ isWinForbidden c = false :=
        fun c hc => hchars c (mem_truncateFileName (mem_trimRight hc))
      refine ⟨⟨h1, h2, h3, fun c hc => ⟨(hch c hc).1, (hch c hc).2.1⟩,
        Nat.le_trans (byteLen_trimRight_le _ _) (byteLen_truncateFileName_le _ limit)⟩,
        fun c hc => (hch c hc).2.2, ?_, Bool.eq_false_iff.mpr hnotres⟩
      intro c hlast
      have hlt := trimRight_last_false hlast
      simp only [Bool.or_eq_false_iff, beq_eq_false_iff_ne] at hlt; exact hlt

/-! ## 5. Universal Post-Fix Soundness Theorems (`∀`) -/

/-- Universal POSIX soundness for arbitrary inputs and any positive byte limit `1 ≤ limit`. -/
theorem sanitizePOSIX_sound (raw : Name) (limit : Nat) (hlo : 1 ≤ limit) :
    ValidPOSIX limit (sanitizePOSIX raw limit) := by
  unfold sanitizePOSIX; dsimp only
  split
  · exact (fallbackName_valid_windows limit hlo).1
  · split
    · exact (fallbackName_valid_windows limit hlo).1
    · rename_i _ hne
      have ⟨h1, h2, h3⟩ := not_empty_or_traversal hne
      refine ⟨h1, h2, h3, ?_, byteLen_truncateFileName_le _ limit⟩
      intro c hc; have hc1 := mem_truncateFileName hc
      unfold replaceSlash at hc1; rw [List.mem_map] at hc1; rcases hc1 with ⟨x, hx, rfl⟩
      have hx2 := mem_trimBoth hx; unfold stripControl at hx2; rw [List.mem_filter] at hx2
      split
      · exact ⟨by decide, by decide⟩
      · rename_i hns; exact ⟨by simpa using hns, by simpa using hx2.2⟩

/-- Universal Windows soundness for arbitrary inputs and any positive byte limit `1 ≤ limit`. -/
theorem sanitizeWindows_sound (raw : Name) (limit : Nat) (hlo : 1 ≤ limit) :
    ValidWindows limit (sanitizeWindows raw limit) := by
  unfold sanitizeWindows; dsimp only
  split
  · exact fallbackName_valid_windows limit hlo
  · apply winPostTruncGuard_sound _ limit hlo
    have hbase : ∀ c ∈ winCleanBase raw, c ≠ '/' ∧ isControlChar c = false ∧ isWinForbidden c = false := by
      intro c hc; have hc1 := mem_trimRight hc
      unfold replaceWinIllegal at hc1; rw [List.mem_map] at hc1; rcases hc1 with ⟨x, hx, rfl⟩
      have hx2 := mem_trimBoth hx; unfold stripControl at hx2; rw [List.mem_filter] at hx2
      split
      · exact ⟨by decide, by decide, by decide⟩
      · rename_i hok
        simp only [Bool.or_eq_true, beq_iff_eq, not_or] at hok
        exact ⟨hok.1, by simpa using hx2.2, Bool.eq_false_iff.mpr hok.2⟩
    intro c hc
    split at hc
    · rcases List.mem_cons.mp hc with rfl | hm
      · exact ⟨by decide, by decide, by decide⟩
      · exact hbase c hm
    · exact hbase c hc

#print axioms prefix_truncation_exposes_reserved_con
#print axioms prefix_truncation_exposes_trailing_dot
#print axioms sanitizePOSIX_sound
#print axioms sanitizeWindows_sound

end PathAlgSanitize
