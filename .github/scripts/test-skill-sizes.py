from pathlib import Path
import re
import unittest


SKILL = Path(__file__).resolve().parents[2] / "plugin/skills/ccx/SKILL.md"


class SkillSizeTest(unittest.TestCase):
    def test_description_and_entry_bounds(self):
        text = SKILL.read_text()
        description = re.search(r"^description: (.*)$", text, re.M).group(1)
        self.assertLessEqual(len(description.encode()), 300)
        self.assertLessEqual(len(text.encode()), 6463)


if __name__ == "__main__":
    unittest.main(verbosity=2)
