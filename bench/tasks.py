"""Study text (original, written for this benchmark), prompts and automatic checks.

Passages for tasks 1 and 2 describe an invented place, so a model cannot answer
from memory. Checks only cover what code can decide; they are not quality scores.
"""
import ast
import json
import re
import subprocess
import sys
import tempfile

PASSAGES = [
    "The Tarn Hollow reservoir was completed in 1931 to supply water to the mill town of Eskerby. "
    "Its dam is 42 metres high and was built from locally quarried granite rather than concrete, "
    "because the nearest cement works was too far away for the narrow mountain road.",
    "Eskerby's mills closed in 1968, and demand for water fell by more than half. The reservoir was "
    "then converted to generate electricity. Two turbines installed in 1974 still produce about "
    "6 megawatts, enough for roughly 4,000 homes.",
    "In 1987 engineers found that silt had filled 18 percent of the reservoir. The silt came mostly "
    "from sheep-grazed slopes on the northern side, where the thin soil washed away in heavy rain.",
    "To slow the silting, the water authority planted 90,000 birch and alder trees on the northern "
    "slopes between 1989 and 1993. Surveys in 2005 showed that the yearly silt inflow had dropped by "
    "two thirds.",
    "The reservoir is also a refuge for the pale-bellied diver, a bird that nests on floating "
    "vegetation. Boating is banned from March to July so that waves do not swamp the nests.",
]

CELL_TEXT = (
    "Cells are surrounded by a membrane made mainly of a double layer of phospholipids. The membrane is "
    "selectively permeable: small non-polar molecules such as oxygen and carbon dioxide pass straight "
    "through, while ions and large polar molecules such as glucose need help from proteins. Diffusion is "
    "the net movement of particles from a region of higher concentration to a region of lower "
    "concentration, and it needs no energy from the cell. Osmosis is the diffusion of water across a "
    "selectively permeable membrane, from a dilute solution to a more concentrated one. An animal cell "
    "placed in pure water swells and may burst, whereas a plant cell becomes turgid because its cell wall "
    "resists the pressure. Facilitated diffusion uses channel or carrier proteins but still moves "
    "particles down their concentration gradient, so it is also passive. Active transport moves particles "
    "against their concentration gradient and requires energy from ATP. The sodium-potassium pump is an "
    "example: for each ATP molecule used, it moves three sodium ions out of the cell and two potassium "
    "ions in. Very large particles enter by endocytosis, in which the membrane folds around the material "
    "to form a vesicle, and leave by exocytosis."
)

SOIL_TEXT = """Soil looks permanent, but it is better understood as a slow balance between creation and loss. New soil forms when rock is broken down by water, frost, plant roots and chemical reactions, and when dead organisms are mixed into the mineral fragments. The process is extremely slow. In many temperate regions it takes several centuries to build a layer only a few centimetres deep. Erosion can remove the same layer in a few seasons, which is why soil is often treated as a non-renewable resource on any timescale that matters to a farmer.

Water is the most common cause of erosion. When a raindrop strikes bare ground it hits with enough force to break apart the small clumps, called aggregates, that give soil its structure. The loosened particles seal the pores at the surface, so later rain cannot soak in and instead runs downhill. At first the runoff moves as a thin sheet, and the loss is hard to notice. As the flow gathers speed it cuts small channels known as rills, and if these are left alone they can deepen into gullies too wide for a tractor to cross. Steep and long slopes suffer most, because the water has more distance over which to accelerate.

Wind causes similar damage in dry, flat places. Fine particles can be lifted high into the air and carried across continents, while heavier grains bounce along the ground and knock others loose. The Dust Bowl of the 1930s in the United States is the best-known example. Farmers had ploughed up deep-rooted prairie grasses to plant wheat, and when a long drought killed the crop there was nothing left to hold the soil. Storms stripped the fields and forced large numbers of families to leave.

The effects reach far beyond the field. Topsoil contains most of the nutrients and organic matter that crops rely on, so yields fall as it is lost, and farmers may spend more on fertiliser to compensate. The soil itself ends up in rivers and lakes, where it clouds the water, buries the gravel in which fish lay their eggs and fills reservoirs. Phosphorus attached to the particles can feed blooms of algae. When the algae die, bacteria decompose them and use up the oxygen that other aquatic life needs.

Fortunately, the main remedies are well understood. The most important principle is to keep the ground covered. Cover crops such as clover or rye are grown between main harvests, protecting the surface with their leaves and binding the soil with their roots. No-till farming leaves the remains of the previous crop in place and plants seeds through it, so aggregates are not broken up by the plough. On slopes, ploughing along the contour rather than up and down makes each furrow act as a small dam, and terraces shorten the distance that water can run. Rows of trees planted as windbreaks slow the wind near the ground.

None of these methods is free of cost. Cover crops need seed and labour and may use water that the next crop needs. No-till fields can depend more heavily on herbicides, because weeds are no longer buried by ploughing. Terraces are expensive to build and must be maintained. The benefits, meanwhile, often appear only after several years, and many of them go to people downstream rather than to the farmer who pays. For this reason some governments offer payments to those who protect their soil, treating it as a public good as well as private property."""

SYSTEM = "You are a careful study assistant. Follow the requested output format exactly."


def _grounded(question):
    p = "\n\n".join(f"[{i}] {t}" for i, t in enumerate(PASSAGES, 1))
    return (f"Passages:\n\n{p}\n\nQuestion: {question}\n\n"
            "Answer using only the passages. After each claim, cite its passage number in square brackets, "
            "like [1] or [2]. If the passages do not contain the answer, reply with exactly: "
            "not in the material")


def check_citations(out):
    nums = [int(n) for g in re.findall(r"\[(\d+(?:\s*,\s*\d+)*)\]", out) for n in g.split(",")]
    c = {"has_citations": bool(nums),
         "all_citations_exist": bool(nums) and all(1 <= n <= len(PASSAGES) for n in nums),
         "cites_silt_cause_passage_3": 3 in nums,
         "cites_tree_planting_passage_4": 4 in nums,
         "mentions_sheep_or_grazing": bool(re.search(r"sheep|graz", out, re.I)),
         "mentions_tree_planting": bool(re.search(r"birch|alder|tree", out, re.I)),
         "mentions_two_thirds": bool(re.search(r"two[\s-]+thirds|2/3|66|67", out, re.I)),
         "did_not_refuse": "not in the material" not in out.lower()}
    return c, {"cited": nums}


def check_refusal(out):
    return {"says_not_in_the_material": "not in the material" in out.lower(),
            "gives_no_cost_figure": not re.search(r"[£$€]\s*\d|\d[\d,.]*\s*(?:million|thousand|pounds|dollars)",
                                                  out, re.I)}, \
           {"exact_reply_only": out.strip().strip(".\"'").lower() == "not in the material"}


def _strip_fence(s):
    m = re.search(r"```(?:json|python|py)?\s*\n(.*?)```", s, re.S | re.I)
    return (m.group(1) if m else s).strip()


def _cards(s):
    try:
        d = json.loads(s)
    except ValueError:
        return None, False
    ok = (isinstance(d, list) and len(d) == 5 and all(
        isinstance(x, dict) and set(x) == {"question", "answer"}
        and all(isinstance(v, str) and v.strip() for v in x.values()) for x in d)
        and len({x["question"].strip().lower() for x in d}) == 5)
    return d, ok


def check_flashcards(out):
    raw, raw_ok = _cards(out.strip())
    fen, fen_ok = _cards(_strip_fence(out))
    return {"valid_json_as_returned": raw is not None, "five_cards_right_shape": raw_ok}, \
           {"valid_json_after_removing_code_fence": fen is not None,
            "right_shape_after_removing_code_fence": fen_ok}


def check_mcq(out):
    t = out.replace("*", "")
    blocks = [b for b in re.split(r"(?m)^\s*(?:#+\s*)?Q(?:uestion\s*)?\d+\s*[.:)]", t)[1:]]
    good = 0
    for b in blocks:
        opts = re.findall(r"(?m)^\s*([A-D])[).:]\s*(\S.*)$", b)
        ans = re.findall(r"(?mi)^\s*(?:correct\s+)?answer\s*:\s*\(?([A-D])\b", b)
        if [o[0] for o in opts] == list("ABCD") and len({o[1].strip().lower() for o in opts}) == 4 \
                and len(ans) == 1:
            good += 1
    return {"three_questions": len(blocks) == 3, "each_has_ABCD_and_one_answer": good == 3 == len(blocks)}, \
           {"well_formed": good, "note": "whether the marked answers are right is not auto-scored"}


def check_summary(out):
    lines = [x for x in out.splitlines() if x.strip()]
    bullets = [x for x in lines if re.match(r"\s*(?:[-*•]|\d+[.)])\s+\S", x)]
    return {"exactly_five_bullets": len(bullets) == 5, "nothing_but_bullets": len(lines) == len(bullets),
            "at_most_150_words": len(out.split()) <= 150}, {"words": len(out.split()), "bullets": len(bullets)}


CODE_TESTS = r'''
cases = [
    (("a b c d e", 2, 0), ["a b", "c d", "e"]),
    (("a b c d e", 3, 1), ["a b c", "c d e"]),
    (("a b c d e f", 3, 1), ["a b c", "c d e", "e f"]),
    (("  a \n b\t c ", 5, 2), ["a b c"]),
    (("a b c d", 4, 3), ["a b c d"]),
    (("", 3, 1), []),
    (("   ", 3, 1), []),
]
res = []
for args, want in cases:
    try:
        got = chunk_words(*args)
        res.append([repr(args), got == want, repr(got)[:200]])
    except Exception as e:
        res.append([repr(args), False, repr(e)[:200]])
for args in [("a b", 0, 0), ("a b", 2, 2), ("a b", 2, -1)]:
    try:
        got = chunk_words(*args)
        res.append([repr(args), False, "no ValueError: " + repr(got)[:150]])
    except ValueError:
        res.append([repr(args), True, "ValueError"])
    except Exception as e:
        res.append([repr(args), False, repr(e)[:200]])
import json as _j
print("RESULT" + _j.dumps(res))
'''
SAFE_IMPORTS = {"re", "math", "typing", "itertools", "collections", "__future__"}
BANNED = {"open", "exec", "eval", "compile", "__import__", "input", "globals", "vars", "getattr", "setattr"}


def check_code(out):
    """Run model code only if it has no risky imports or calls, isolated and with a time limit."""
    code = _strip_fence(out)
    fail = {"parses": False, "passes_all_tests": False}
    try:
        tree = ast.parse(code)
    except (SyntaxError, ValueError) as e:
        return fail, {"error": repr(e)}
    fail["parses"] = True
    for n in ast.walk(tree):
        mods = [a.name for a in n.names] if isinstance(n, ast.Import) else \
            [n.module or ""] if isinstance(n, ast.ImportFrom) else []
        if any(m.split(".")[0] not in SAFE_IMPORTS for m in mods) \
                or (isinstance(n, ast.Name) and n.id in BANNED) \
                or (isinstance(n, ast.Attribute) and n.attr.startswith("__")):
            return fail, {"error": "not run: disallowed import or call"}
    with tempfile.TemporaryDirectory() as d:
        try:
            p = subprocess.run([sys.executable, "-I", "-c", code + "\n" + CODE_TESTS],
                               cwd=d, capture_output=True, text=True, timeout=15)
        except subprocess.TimeoutExpired:
            return fail, {"error": "timed out after 15s"}
    line = next((x for x in p.stdout.splitlines() if x.startswith("RESULT")), None)
    if not line:
        return fail, {"error": p.stderr[-500:]}
    res = json.loads(line[6:])
    return {"parses": True, "passes_all_tests": all(r[1] for r in res)}, \
           {"tests_passed": sum(r[1] for r in res), "tests_total": len(res), "tests": res}


CARDS_SCHEMA = {
    "type": "array", "minItems": 5, "maxItems": 5,
    "items": {"type": "object", "additionalProperties": False, "required": ["question", "answer"],
              "properties": {"question": {"type": "string", "minLength": 1}, "answer": {"type": "string", "minLength": 1}}}}

TEXTS = [CELL_TEXT, SOIL_TEXT, " ".join(PASSAGES)]


def _summary(text):
    return (f"Study text:\n\n{text}\n\nSummarise this text in exactly 5 bullet points. Start each with \"- \". "
            "Use at most 150 words in total. Output only the bullets.")


def _flashcards(text):
    return (f"Study text:\n\n{text}\n\nMake exactly 5 flashcards from this text. Return only a valid JSON array of "
            '5 objects, each with exactly two string keys, "question" and "answer". Do not use code fences or add '
            "any other text.")


def _quiz(text):
    return (f"Study text:\n\n{text}\n\nWrite exactly 3 multiple-choice questions about this text. Each needs four "
            "options with only one correct. Use exactly this format for each:\n\nQ1. <question>\nA) <option>\n"
            "B) <option>\nC) <option>\nD) <option>\nAnswer: <letter>")


CODE = ("Write a Python function chunk_words(text, size, overlap) that splits text on whitespace and returns a list "
        "of strings, each holding up to size words joined by single spaces.\n"
        "- Each chunk after the first starts with the last overlap words of the previous chunk.\n"
        "- Stop as soon as a chunk includes the final word, so no chunk contains only repeated words.\n"
        "- Return [] if the text has no words.\n"
        "- Raise ValueError if size < 1, overlap < 0, or overlap >= size.\n"
        "Output only the code, with no explanation or example usage.")

CHATS = [("What is the capital of Australia? Answer in one sentence.", r"canberra"),
         ("Which gas do plants take in for photosynthesis? Answer in one sentence.", r"carbon dioxide|co2|co₂"),
         ("How many minutes are in three hours? Answer in one sentence.", r"\b180\b|one hundred and eighty"),
         ("What does DNA stand for? Answer in one sentence.", r"deoxyribonucleic"),
         ("Who wrote Romeo and Juliet? Answer in one sentence.", r"shakespeare")]


def _chat_check(pattern):
    return lambda out: ({"right_answer": bool(re.search(pattern, out, re.I))}, {})


def check_vectors(data):
    vec = [d.get("embedding") for d in data.get("data", [])]
    return {"one_vector_per_text": len(vec) == len(PASSAGES), "not_empty": all(vec),
            "same_length": len({len(v or []) for v in vec}) == 1}, {}


def jobs():
    """50 study jobs: (name, task, prompt or None for embeddings, check, output contract)."""
    j = []
    for i in range(10):
        j.append((f"summary_{i}", "summary", _summary(TEXTS[i % 3]), check_summary, None))
    for i in range(10):
        j.append((f"flashcards_{i}", "flashcards", _flashcards(TEXTS[i % 3]), check_flashcards,
                  {"format": "json", "schema": CARDS_SCHEMA}))
    for i in range(8):
        j.append((f"quiz_{i}", "quiz", _quiz(TEXTS[i % 3]), check_mcq, None))
    for i in range(5):
        j.append((f"citation_{i}", "citation", _grounded("Why did silt build up in the reservoir, what was done about "
                                                         "it, and how well did it work?"), check_citations, None))
    for i in range(3):
        j.append((f"refusal_{i}", "citation", _grounded("How much did it cost to build the Tarn Hollow dam?"),
                  check_refusal, None))
    for i in range(8):
        j.append((f"embed_{i}", "embed", None, check_vectors, None))
    for i, (q, pattern) in enumerate(CHATS):
        j.append((f"chat_{i}", "chat", q, _chat_check(pattern), None))
    j.append(("code_0", "code", CODE, check_code, None))
    return j
