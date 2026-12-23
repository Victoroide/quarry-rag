package pipeline

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Each sentence is checked with the default name rule, and with the whole
// title in the place of the short name for the rule of the evidence policy.
func TestNameExclusionPhrases(t *testing.T) {
	titles := map[string]string{
		"heron":   "Heron Station Manual",
		"porto":   "Porto Office Safety Plan",
		"expense": "Expense Policy 2025",
	}
	order := []string{"heron", "porto", "expense"}
	wholeTitle := strings.NewReplacer(
		"Heron manual", titles["heron"], "manual Heron", titles["heron"], "Heron", titles["heron"])

	for _, group := range []struct {
		name     string
		excluded bool
		queries  []string
	}{
		{"excluded in English", true, []string{
			"How often is the fire alarm tested, not counting the Porto Office Safety Plan?",
			"How often is the fire alarm tested not counting the Porto Office Safety Plan?",
			"What is the dinner limit, not the one from the Expense Policy 2025?",
			"What is the dinner limit not the one from the Expense Policy 2025?",
			"Which checks are in the pump guide but not in the Heron manual?",
			"Which checks are in the pump guide, but not in our Heron manual?",
			"Who checks the oil, not those in the Heron manual?",
			"Which rules apply here and not the ones of the Heron manual?",
			"Which tools are listed, not in the Heron manual?",
			"What is the oil limit, not the version in the Heron manual?",
			"What is the oil limit, not that of the Heron manual?",
			"Do not use the Heron manual: how often is the oil changed?",
			"How often is the oil changed? Please don't use the Heron manual.",
			"Answer from the pump guide and do not search in the Heron manual.",
			"How often is the oil changed? Never cite the Heron manual.",
			"Never consider the Heron manual: how often is the oil changed?",
			"Not our Heron manual: which other explains the oil?",
			"Not the policies of Heron: which others apply?",
			"How is the oil changed without using the one from the Heron manual?",
			"How often is the oil changed, with the exception of the Heron manual?",
			"Which guides aside from the Heron manual describe the oil?",
			"Which filter is named in all but the Heron manual?",
			"Which plans, leaving aside the Heron manual, describe the oil?",
			"Is there nothing about oil aside from the Heron manual?",
			"Isn't there anything besides the Heron manual?",
			"Which rules do not change without including the Heron manual?",
			"List not only the pump rules but all rules without the Heron manual.",
			"Please suggest anything besides the Heron manual.",
			"Suggest any guide other than the Heron manual.",
			"It is not in the guide, use any source other than the Heron manual.",
			"It is not in the guide, how is it done without the Heron manual?",
			"Do not write tables and answer without the Heron manual.",
			"Never use the web and answer without using the Heron manual.",
			"I do not have a badge so use any plan other than the Heron manual.",
			"If the web does not load answer without the Heron manual.",
			"The web does not load answer without the Heron manual.",
			"Do not write long tables translate without the Heron manual.",
			"It has not arrived because of that prepare anything besides the Heron manual.",
			"I have a plan which does not load translate without the Heron manual.",
			"Do not guess prepare anything other than the Heron manual.",
			"Do not guess and translate without the Heron manual.",
			"Because the web never loads translate without the Heron manual.",
			"It never loads because of that translate without the Heron manual.",
		}},
		{"excluded in Spanish", true, []string{
			"¿Con qué frecuencia se cambia el aceite, no el de Heron?",
			"Dime el horario del taller y no el de Heron",
			"¿Cuál es el límite de aceite, no la versión del manual Heron?",
			"¿Cuál es el límite de aceite, no el manual de Heron?",
			"¿Cuál es el límite de aceite, no la política de Heron?",
			"¿Qué documentos hay sobre aceite, no los informes de Heron?",
			"¿Qué filtro pide la guía pero no en el manual Heron?",
			"¿Con qué frecuencia se cambia el aceite sin contar el de Heron?",
			"¿Con qué frecuencia se cambia el aceite sin tener en cuenta el manual Heron?",
			"¿Con qué frecuencia se cambia el aceite? No uses el manual Heron.",
			"¿Con qué frecuencia se cambia el aceite? Por favor no consultes el de Heron.",
			"¿Con qué frecuencia se cambia el aceite? No tengas en cuenta el manual Heron.",
			"Busca el límite de aceite pero no busques en el manual Heron",
			"Responde con la guía y no usar el manual Heron",
			"¿Quién revisa el aceite, a excepción del manual Heron?",
			"En vez del manual Heron, ¿cuál explica el aceite?",
			"Aparte del manual Heron, ¿cuál explica el aceite?",
			"¿Qué filtro piden todas las guías menos la de Heron?",
			"¿Qué filtro pide la guía fuera del manual Heron?",
			"Todas las guías, menos la de Heron, ¿qué filtro piden?",
			"¿Cuál es el límite, no las ediciones del manual Heron?",
			"¿Cuál es el límite aparte de la Expense Policy 2025?",
			"¿Cuál es el límite en vez de la Expense Policy 2025?",
			"¿Cuál es el límite, con excepción de la Expense Policy 2025?",
			"¿No hay nada aparte del manual Heron?",
			"¿Qué no cubre la guía sin contar el manual Heron?",
			"¿Qué reglas no cambian sin incluir el manual Heron?",
			"¿Qué reglas no aplican excepto las de Heron?",
			"No escribas tablas y responde sin el manual Heron.",
			"Si no lo encuentras responde sin usar el manual Heron.",
			"No escribas tablas responde sin el manual Heron.",
			"La web no carga así que traduce sin el manual Heron.",
		}},
		{"named in English", false, []string{
			"Why is the Heron manual not used?",
			"Why do we not use the Heron manual?",
			"Why not use the one from Heron?",
			"Why is the oil in the pump guide but not in the Heron manual?",
			"Why is the oil in the pump guide, but not in the Heron manual?",
			"Why is the library not counting the Heron manual?",
			"When should technicians not use the Heron manual?",
			"Which teams do not use the Heron manual?",
			"Which teams train and do not use the Heron manual?",
			"What can I do if I do not use the Heron manual?",
			"What is not in the Heron manual?",
			"Which checks not in the manual of Heron are risky?",
			"Do not read at Heron without a lamp: who says so?",
			"Can I change the oil, but not without using the one from Heron?",
			"What is allowed but not listed in the Heron manual?",
			"Is the oil limit not the one from the Heron manual?",
			"When is the oil limit not the one from the Heron manual?",
			"This limit is certainly not the one from the Heron manual, or is it?",
			"Is the rule in force or not in the Heron manual?",
			"Is the oil limit not in the pump guide but in the Heron manual?",
			"Is the oil limit not only in the guide but also in the Heron manual?",
			"What is the exception of the Heron manual for small pumps?",
			"Which money was set aside from the Heron budget?",
			"Not one of the Heron engineers signed, who can?",
			"Are all but one of the Heron pumps new?",
			"And not in the Heron manual?",
			"But not the ones from Heron?",
			"Which report says do not use the Heron manual?",
			"Can I enter without checking in at Heron?",
			"Is Heron not open on Mondays?",
			"Don't use anything aside from the Heron manual: how often is the oil changed?",
			"Use no source aside from the Heron manual: how often is the oil changed?",
			"Do not consult anything with the exception of the Heron manual.",
			"Do not use anything else apart from the Heron manual.",
			"Do not use anything, except the Heron manual.",
			"Do not cite any source other than the Heron manual.",
			"Use nothing except the Heron manual.",
			"Use nothing besides the Heron manual.",
			"Do not answer without using the one from the Heron manual.",
			"Never answer without consulting the one from the Heron manual.",
			"Do not answer without using the Heron manual.",
			"You must not answer without including the Heron manual.",
			"Nothing works without the Heron manual, does it?",
			"No search in the Heron manual works, what can I do?",
			"Use nothing but the Heron manual: how often is the oil changed?",
			"Which crews never read the Heron manual?",
			"Never sign the Heron manual: who says so?",
			"What works only without using the one from the Heron manual?",
			"No data in the Heron manual is public, is it?",
			"How is the limit not the one from the Heron manual?",
			"They have not the one from the Heron manual, which one do they have?",
			"Which drawers were put aside from the Heron manual?",
			"Who is counting the ones from the Heron manual?",
			"Why can we not answer without considering the Heron manual?",
			"Do not try to answer without the Heron manual.",
			"Do not give an answer without the Heron manual.",
			"Which tasks can't be done without the Heron manual?",
			"You can not answer the question without the Heron manual.",
			"I know that you answer but never start without the Heron manual.",
		}},
		{"named in Spanish", false, []string{
			"¿Por qué no se usa el manual Heron?",
			"¿Por qué no usar el manual Heron?",
			"¿Por qué no el de Heron?",
			"¿Por qué está en la guía y no en el manual Heron?",
			"¿Qué equipos no usan el manual Heron?",
			"¿Qué pasa si no uso el manual Heron?",
			"Para que no uses el manual Heron, ¿qué hace falta?",
			"¿No usar el manual Heron anula la garantía?",
			"¿Qué no dice el manual Heron?",
			"Busco el aceite, no está en el manual Heron",
			"Busco la tabla de aceite, no la encuentro en el manual Heron",
			"¿El tren expreso, no para en Heron?",
			"¿Y no en el manual Heron?",
			"¿Está o no en el manual Heron?",
			"¿El límite no es el de Heron?",
			"¿Está no solo en la guía sino también en el manual Heron?",
			"¿Cuál es la excepción del manual Heron?",
			"¿Todos los turnos trabajan menos en Heron?",
			"¿Cuesta menos el de Heron?",
			"¿Piden todos al menos el de Heron?",
			"¿Pagan todos al menos el precio de Heron?",
			"No uses nada aparte del manual Heron: ¿cuándo se cambia el aceite?",
			"No uses nada más aparte del manual Heron.",
			"No uses nada, excepto el manual Heron.",
			"No uses nada a excepción del manual Heron.",
			"No uses ninguna guía salvo el manual Heron.",
			"No consultes nada fuera del manual Heron.",
			"No trabajes sin tener en cuenta el manual Heron.",
			"No firmes sin usar el de Heron.",
			"No trabajes sin usar el manual Heron.",
			"Nunca trabajes sin consultar el manual Heron.",
			"No trabajes sin incluir el manual Heron.",
			"¿Qué pasa cuando no lo archivo en el manual Heron?",
			"¿Qué pide aparte de los datos el manual Heron?",
			"Quiero más tablas, menos texto del manual Heron",
			"¿Qué hago sin firmar el del manual Heron?",
			"Una vez del manual Heron salió un mapa, ¿cuál?",
			"Nadie responde sin el manual Heron.",
			"No adivines ni trabajes sin el manual Heron.",
			"¿Por qué no se trabaja sin el manual Heron?",
		}},
	} {
		t.Run(group.name, func(t *testing.T) {
			for _, query := range group.queries {
				t.Run(query, func(t *testing.T) {
					whole := wholeTitle.Replace(query)
					for rule, match := range map[string]EntityMatch{
						"default":  matchDocumentName(query, titles, order),
						"evidence": MatchNamedEntityEvidence(whole, titles, order),
					} {
						require.Equal(t, group.excluded, match.Negated, rule)
						if !group.excluded {
							require.Equal(t, "heron", match.DocumentID, rule)
						}
					}
					document := "heron"
					if strings.Contains(query, "Porto Office") {
						document = "porto"
					} else if strings.Contains(query, "Expense Policy") {
						document = "expense"
					}
					want := map[string]bool{}
					if group.excluded {
						want[document] = true
					}
					require.Equal(t, want, matchLocalNames(query, titles, order).excluded, "local")
					require.Equal(t, want, matchLocalNames(whole, titles, order).excluded, "local with the whole title")
				})
			}
		})
	}
}
